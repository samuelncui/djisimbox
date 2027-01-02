package gateway

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/samuelncui/djisimbox/internal/agent"
	"github.com/samuelncui/djisimbox/internal/assistant"
	"github.com/samuelncui/djisimbox/internal/config"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

const (
	// maxLater is how many calls for agents can wait for their time, and maxAsked how many can be asked for within
	// askedWithin, so that an agent that runs wild does not flood anybody.
	maxLater    = 20
	maxAsked    = 10
	askedWithin = 10 * time.Minute
	// maxOver is how many calls for agents are remembered once they are over, for those who ask late.
	maxOver = 20
	// maxAhead is how far away the time of a call can be, and tooLate how long after it the call is still made when the line
	// is taken or the SIM cannot be used.
	maxAhead = 30 * 24 * time.Hour
	tooLate  = 10 * time.Minute
	// maxCallee and maxGuide bound what an agent writes, in characters, so that the user can see all of it in one message.
	maxCallee = 80
	maxGuide  = 1500
	// minBranches is one for when the goal cannot be reached, and one for another turn.
	minBranches = 2
	// defaultMinutes and maxMinutes are how long a call for an agent may take. Gemini ends a connection after about 10,
	// which begin before the phone rings.
	defaultMinutes = 5
	maxMinutes     = 8
)

var (
	// errandNumber is a number that agents may call. Emergency numbers have up to three digits nearly everywhere, and
	// codes with * or # change settings of the SIM, such as where its calls are forwarded.
	errandNumber = regexp.MustCompile(`^(\+[0-9]{7,20}|[0-9]{4,20})$`)
	// languageTag is the tag of a language with its region, without which Gemini refuses some.
	languageTag = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z]{4})?-([A-Za-z]{2}|[0-9]{3})$`)
	blankLines  = regexp.MustCompile(`\n\s*\n`)
)

// errand is a call that the assistant makes for an agent. The agent has settled it with its own user.
type errand struct {
	id string
	// user is told of the call and can stop it: the one who would be rung for a call to the SIM.
	user  int64
	route config.Route
	label string
	task  agent.Task
	asked time.Time
	// withdrawn ends once the agent does not want the call any more.
	withdrawn context.Context
	withdraw  context.CancelFunc

	mu   sync.Mutex
	call agent.Call
	// message is the one that tells the user of the call; 0 while they have not got it.
	message int64
	// canceled is set once the user does not want a call that has not been dialed, and dialed once it is too late for that.
	canceled, dialed bool
	// answered is when the callee took the call.
	answered time.Time
	// over closes once the call has ended.
	over chan struct{}
	// ready tells of a call for a later time whether there was an assistant to make it.
	ready chan bool
}

func newErrand(id string, user int64, route config.Route, label string, task agent.Task) *errand {
	e := &errand{id: id, user: user, route: route, label: label, task: task, asked: time.Now(),
		call: agent.Call{ID: id, Number: task.Number, Callee: task.Callee, State: agent.Scheduled, At: task.At},
		over: make(chan struct{}), ready: make(chan bool, 1)}
	e.withdrawn, e.withdraw = context.WithCancel(context.Background())
	return e
}

// scheduled reports whether the call has a time of its own, rather than being made at once.
func (e *errand) scheduled() bool { return !e.task.At.IsZero() }

func (e *errand) read() agent.Call {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.call
}

// said takes the conversation so far.
func (e *errand) said(lines []telegram.Line) {
	conversation := make([]agent.Line, 0, len(lines))
	for _, line := range lines {
		speaker := agent.SpeakerCallee
		if line.Assistant {
			speaker = agent.SpeakerAI
		}
		conversation = append(conversation, agent.Line{Speaker: speaker, Text: line.Text})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.call.Conversation = conversation
}

// talks says who talks on the call from now on: the assistant, or the user.
func (e *errand) talks(state agent.State) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.call.State = state
	if state == agent.Talking {
		e.answered = time.Now()
	}
}

// begin makes a call that has not begun go to the phone, if start can take it there. in is false when it has begun or is
// over.
func (e *errand) begin(start func() bool) (in, begun bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.call.State != agent.Scheduled {
		return false, false
	}
	if !start() {
		return true, false
	}
	e.call.State = agent.Calling
	return true, true
}

// postpone puts a call for a later time back that could not be made yet.
func (e *errand) postpone() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.call.State = agent.Scheduled
}

// refuse ends a call that has not begun; false means that it has, or is over.
func (e *errand) refuse(outcome agent.Outcome, problem string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.call.State != agent.Scheduled {
		return false
	}
	e.call.State, e.call.Outcome, e.call.Problem = agent.Ended, outcome, problem
	close(e.over)
	return true
}

// cancel stops the call for the user, as long as nobody has been called. Somebody may be about to do that.
func (e *errand) cancel() bool {
	if e.refuse(agent.Canceled, "") {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.call.State != agent.Calling || e.dialed {
		return false
	}
	e.canceled = true
	e.withdraw()
	return true
}

// dial reports whether the call is still wanted, after which it cannot be canceled any more.
func (e *errand) dial() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dialed = e.withdrawn.Err() == nil
	return e.dialed
}

// errands are the calls for agents, the latest last.
type errands struct {
	mu   sync.Mutex
	list []*errand
	// path is the file with the calls that wait for their time.
	path string
}

// find returns the errand with an ID, or nil.
func (e *errands) find(id string) *errand {
	e.mu.Lock()
	defer e.mu.Unlock()
	i := slices.IndexFunc(e.list, func(e *errand) bool { return e.id == id })
	if i < 0 {
		return nil
	}
	return e.list[i]
}

// add takes a new errand unless there are too many.
func (e *errands) add(next *errand) error {
	// See how many there are.
	e.mu.Lock()
	defer e.mu.Unlock()
	later, open, asked := 0, 0, 0
	for _, errand := range e.list {
		switch errand.read().State {
		case agent.Ended:
		case agent.Scheduled:
			later++
		default:
			open++
		}
		if time.Since(errand.asked) < askedWithin {
			asked++
		}
	}
	switch {
	case later >= maxLater:
		return fmt.Errorf("%d calls wait for their time already; end one with end_call first", later)
	case asked >= maxAsked:
		return fmt.Errorf("%d calls were asked for within %d minutes; ask again later", asked, askedWithin/time.Minute)
	}

	// Forget the oldest that is over.
	e.list = append(e.list, next)
	if len(e.list)-open-later > maxOver {
		i := slices.IndexFunc(e.list, func(e *errand) bool { return e.read().State == agent.Ended })
		e.list = slices.Delete(e.list, i, i+1)
	}
	return nil
}

// drop forgets an errand that came to nothing at once.
func (e *errands) drop(errand *errand) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := slices.Index(e.list, errand); i >= 0 {
		e.list = slices.Delete(e.list, i, i+1)
	}
}

// Agents offers phone calls to AI agents.
func (g *Gateway) Agents() agent.Calls { return agentCalls{g} }

// agentCalls is a Gateway as the agents see it.
type agentCalls struct{ g *Gateway }

// SIMs implements agent.Calls.
func (a agentCalls) SIMs(context.Context) ([]agent.SIM, error) {
	if err := a.g.errandsOff(); err != nil {
		return nil, err
	}
	sims := make([]agent.SIM, 0, len(a.g.cfg.Routes))
	for _, route := range a.g.cfg.Routes {
		sim := agent.SIM{SIM: a.g.labelFor(route), Number: a.g.numberOf(route), CanCall: true}
		if err := a.g.callable(route); err != nil {
			sim.CanCall, sim.Problem = false, err.Error()
		}
		sims = append(sims, sim)
	}
	return sims, nil
}

// errandsOff tells why no calls can be made for agents at all, or nil.
func (g *Gateway) errandsOff() error {
	switch {
	case g.phone == nil:
		return errors.New("phone calls are not set up; the owner has to run djisimbox setup")
	case g.assistant == nil:
		return errors.New("the AI that talks on calls is not set up; the owner has to add gemini.api_key to the credentials of djisimbox")
	}
	return nil
}

// numberOf is the phone number of a route's SIM, if anybody knows it.
func (g *Gateway) numberOf(route config.Route) string {
	if sim, _ := g.live.SIM(route.ICCID); sim.Number != "" {
		return sim.Number
	}
	return route.Number
}

// callable tells why no calls can be made for agents from a route's SIM now, or nil.
func (g *Gateway) callable(route config.Route) error {
	if err := g.errandsOff(); err != nil {
		return err
	}
	if route.CallsOff() {
		return errors.New("the owner turned calls off for this SIM")
	}
	return g.ready(route.ICCID)
}

// Place implements agent.Calls.
func (a agentCalls) Place(ctx context.Context, task agent.Task) (agent.Call, error) {
	// Refuse what cannot be done before anybody is told. A SIM that cannot be used now may be there at a later time.
	g := a.g
	if err := g.errandsOff(); err != nil {
		return agent.Call{}, err
	}
	task, err := checkTask(task, time.Now())
	if err != nil {
		return agent.Call{}, err
	}
	route, err := g.errandRoute(task.SIM)
	if err != nil {
		return agent.Call{}, err
	}
	for _, own := range g.cfg.Routes { // An agent that mixes up the two numbers would have the SIM call itself.
		if task.Number == normalize(g.numberOf(own)) {
			return agent.Call{}, errors.New("number is that of one of the SIMs here, not of somebody to call")
		}
	}
	if err := g.callable(route); err != nil && (task.At.IsZero() || route.CallsOff()) {
		return agent.Call{}, fmt.Errorf("this SIM cannot make calls now: %w", err)
	}
	user, err := strconv.ParseInt(route.Recipients[0], 10, 64)
	if err != nil {
		return agent.Call{}, err
	}
	e := newErrand(simbox.NewID(), user, route, g.labelFor(route), task)
	if err := g.errands.add(e); err != nil {
		return agent.Call{}, err
	}
	g.log.Info("an agent has a call made", "sim_suffix", suffix(route.ICCID), "scheduled", e.scheduled())

	// A call at once begins now or not at all: the agent is there to ask again.
	if !e.scheduled() {
		if _, begun := e.begin(func() bool { return g.submit(job{errand: e}) }); !begun {
			g.errands.drop(e)
			return agent.Call{}, errors.New("another call is going on; try again once it is over")
		}
		g.tasks.Go(func() { g.announce(e) })
		return e.read(), nil
	}

	// One at a later time must not be forgotten when the program starts again.
	if g.keep(e) != nil {
		g.errands.drop(e)
		return agent.Call{}, errors.New("calls for a later time cannot be kept on this device; its log has the details")
	}
	g.tasks.Go(func() { g.attend(e) })
	return e.read(), nil
}

// announce sends the user the message about a call, by which they can stop it. It reports whether they have got it.
func (g *Gateway) announce(e *errand) bool {
	text, keyboard := g.notice(e)
	message := g.sendWith(context.Background(), e.user, text, keyboard)
	e.mu.Lock()
	e.message = message
	e.mu.Unlock()
	_ = g.keep(e)
	return message != 0
}

// missed tells the user that a call for a later time is not made. They count on it, so they get more than a change of an
// old message.
func (g *Gateway) missed(e *errand) {
	parts := telegram.FormatCallRecord(telegram.CallRecord{Language: g.cfg.Language, Outgoing: true,
		Number: e.task.Number, Outcome: telegram.Failed, Label: e.label, Problem: g.words().errandMissed})
	g.tasks.Go(func() { g.deliver(e.user, parts) })
}

// notice is the text of the message about a call, and its button, as they are now.
func (g *Gateway) notice(e *errand) (string, telegram.Keyboard) {
	call, w := e.read(), g.words()
	text := telegram.FormatErrand(telegram.Errand{Language: g.cfg.Language, Label: e.label, Number: e.task.Number,
		Callee: e.task.Callee, Guide: e.task.Guide.Text(g.words().guide), At: e.task.At, Minutes: e.task.MaxMinutes, Spoken: e.task.Language})
	now := w.errandBegun
	var keyboard telegram.Keyboard
	switch {
	case call.State == agent.Scheduled:
		now, keyboard = fmt.Sprintf(w.errandScheduled, g.elapsed(time.Until(e.task.At))), telegram.CancelButton(g.cfg.Language, e.id)
	case call.Outcome == agent.Canceled:
		now = w.errandCanceled
	case call.Outcome == agent.Withdrawn:
		now = w.errandWithdrawn
	case call.Outcome == agent.Missed:
		now = w.errandMissed
	}
	return text + "\n\n" + now, keyboard
}

// show brings the message about a call up to date.
func (g *Gateway) show(e *errand) {
	e.mu.Lock()
	message := e.message
	e.mu.Unlock()
	text, keyboard := g.notice(e)
	g.replace(context.Background(), e.user, message, text, keyboard)
}

// attend sees a call for a later time through until it begins or is refused, also after the program was started again.
func (g *Gateway) attend(e *errand) {
	// One that the configuration does not allow any more is over already.
	if e.read().State == agent.Ended {
		g.missed(e)
		if e.task.Guide.Goal != "" { // Otherwise only its message still has what an earlier version was told.
			g.show(e)
		}
		return
	}

	// Tell the user now, again and again until they can be reached, and wait for the time of the call.
	e.mu.Lock()
	told := e.message != 0
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(e.withdrawn)
	defer cancel()
	due := g.alarm(ctx, e.task.At)
	for waiting := true; waiting; {
		var again <-chan time.Time
		if !told {
			if told = g.announce(e); !told {
				again = time.After(g.resend)
			}
		}
		select {
		case <-again:
		case <-due:
			waiting = false
		case <-e.over:
			waiting = false
		case <-e.withdrawn.Done():
			waiting = false
		case <-g.stopped:
			return
		}
	}

	// Another call may go on, or the modem may just start; that is over soon, or the call is not made.
	ticker := time.NewTicker(g.tick)
	defer ticker.Stop()
	for !g.launch(e) {
		select {
		case <-ticker.C:
		case <-g.stopped:
			return
		}
	}
	if e.read().Outcome != "" {
		_ = g.keep(e) // A call that begins is taken out of the file before it is dialed.
	}
	g.show(e)
}

// launch makes a call whose time has come. It reports false when that may still work later.
func (g *Gateway) launch(e *errand) bool {
	switch {
	case e.withdrawn.Err() != nil:
		e.refuse(agent.Withdrawn, "")
		return true
	case time.Since(e.task.At) > g.tooLate:
		if e.refuse(agent.Missed, "until long after its time, the line was taken, the SIM could not be used or the program did not run") {
			g.missed(e)
		}
		return true
	case g.callable(e.route) != nil:
		return e.read().State != agent.Scheduled
	}
	in, begun := e.begin(func() bool { return g.submit(job{errand: e}) })
	if !begun {
		return !in
	}

	// The network may be away just now, and with it the assistant.
	select {
	case ready := <-e.ready:
		if ready {
			return true
		}
	case <-g.stopped:
		return true
	}
	select {
	case <-time.After(10 * g.tick):
	case <-g.stopped:
	}
	return false
}

// alarm returns a channel that closes once the clock shows a time, unless ctx ends before. It looks at the clock again and
// again, because that of a board without a battery is wrong after a start and is set later.
func (g *Gateway) alarm(ctx context.Context, at time.Time) <-chan struct{} {
	rings := make(chan struct{})
	go func() {
		ticker := time.NewTicker(g.tick)
		defer ticker.Stop()
		for time.Now().Before(at) {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
		close(rings)
	}()
	return rings
}

// cancel stops a call for a later time for the user, and returns the text to show briefly.
func (g *Gateway) cancel(user int64, id string) string {
	e := g.errands.find(id)
	if e == nil || e.user != user || !e.cancel() {
		return g.words().errandOver
	}
	_ = g.keep(e)
	return ""
}

// Call implements agent.Calls.
func (a agentCalls) Call(ctx context.Context, id string, wait time.Duration) (agent.Call, error) {
	e := a.g.errands.find(id)
	if e == nil {
		return agent.Call{}, errors.New("there is no such call; the program forgets the calls that are over when it starts again")
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-e.over:
	case <-timer.C:
	case <-ctx.Done():
	case <-a.g.stopped:
	}
	return e.read(), nil
}

// End implements agent.Calls.
func (a agentCalls) End(ctx context.Context, id string) (agent.Call, error) {
	// The call is hung up by those who have it, which takes a moment. One that the user talks on is theirs.
	if e := a.g.errands.find(id); e != nil {
		e.mu.Lock()
		if e.call.State == agent.WithOwner {
			e.mu.Unlock()
			return agent.Call{}, errors.New("the owner has taken this call over, and ends it themselves")
		}
		e.withdraw()
		e.mu.Unlock()
	}
	return a.Call(ctx, id, 10*time.Second)
}

// visible removes the characters that do not show: the user can read what the AI is told, so nothing else may reach it.
func visible(text string) string {
	return strings.Map(func(char rune) rune {
		switch {
		case char == '\n':
			return char
		case unicode.IsSpace(char):
			return ' ' // There are many kinds, which look the same.
		case char == '\u2800', char == '\U0001D159', unicode.In(char, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			return -1
		case unicode.IsGraphic(char):
			return char
		}
		return -1
	}, strings.ToValidUTF8(text, ""))
}

// checkTask completes a task, or tells the agent what is wrong with it.
func checkTask(task agent.Task, now time.Time) (agent.Task, error) {
	task.Number = normalize(task.Number)
	task.Callee = strings.Join(strings.Fields(visible(task.Callee)), " ")
	if task.MaxMinutes == 0 {
		task.MaxMinutes = defaultMinutes
	}
	switch {
	case !errandNumber.MatchString(task.Number):
		return task, errors.New("number must be a phone number such as +6591234567; emergency numbers and service codes are refused")
	case task.Callee == "" || utf8.RuneCountInString(task.Callee) > maxCallee:
		return task, fmt.Errorf("callee must say who is called in at most %d characters", maxCallee)
	case !languageTag.MatchString(task.Language):
		return task, errors.New("language must be the tag of the language to begin in, with its region, such as en-US, zh-CN or ja-JP")
	case task.MaxMinutes < 1 || task.MaxMinutes > maxMinutes:
		return task, fmt.Errorf("max_minutes must be between 1 and %d", maxMinutes)
	case !task.At.IsZero() && (task.At.Before(now) || task.At.Sub(now) > maxAhead):
		return task, fmt.Errorf("at must be a time within the next %d days; the clock of the program shows %s. Leave it out for a call at once",
			maxAhead/(24*time.Hour), now.In(task.At.Location()).Format(time.RFC3339))
	}
	guide, err := checkGuide(task.Guide)
	task.Guide = guide
	return task, err
}

// checkGuide cleans a guide, or tells the agent what it lacks.
func checkGuide(guide agent.Guide) (agent.Guide, error) {
	// The two turns that every call can take are named, because an agent thinks of the good one only.
	if len(guide.Branches) < minBranches {
		return guide, fmt.Errorf("guide.branches needs at least %d entries: what the AI does when the goal cannot be reached, "+
			"and when somebody else answers or asks for something that you can foresee", minBranches)
	}
	type part struct {
		name string
		text *string
	}
	parts := []part{{"for_whom", &guide.ForWhom}, {"goal", &guide.Goal}, {"may_say", &guide.MaySay}, {"may_agree", &guide.MayAgree}}
	guide.Branches = slices.Clone(guide.Branches)
	for i := range guide.Branches {
		parts = append(parts, part{"branches.if", &guide.Branches[i].If}, part{"branches.then", &guide.Branches[i].Then})
	}

	for _, part := range parts {
		*part.text = blankLines.ReplaceAllString(strings.TrimSpace(visible(*part.text)), "\n\n")
		if *part.text == "" {
			return guide, fmt.Errorf("guide.%s is empty; the AI knows nothing but the guide, so say it even if there is nothing special", part.name)
		}
	}
	if length := utf8.RuneCountInString(guide.Text([5]string{})); length > maxGuide {
		return guide, fmt.Errorf("the guide has %d characters, more than %d; leave out what the call does not need", length, maxGuide)
	}
	return guide, nil
}

// errandRoute finds the SIM that an agent chose by its name or number. Without a choice, there must be only one to
// call from.
func (g *Gateway) errandRoute(sim string) (config.Route, error) {
	// An agent that chose wrong is told what there is.
	var fits []config.Route
	var names []string
	number := normalize(sim)
	if sim == "" {
		// One that is not plugged in is no choice.
		for _, route := range g.cfg.Routes {
			if g.callable(route) == nil {
				fits = append(fits, route)
			}
		}
		if len(fits) == 1 {
			return fits[0], nil
		}
		fits = nil
	}
	for _, route := range g.cfg.Routes {
		label := g.labelFor(route)
		names = append(names, strconv.Quote(label))
		switch {
		case sim == "" && !route.CallsOff(), sim != "" && sim == label, number != "" && number == normalize(g.numberOf(route)):
			fits = append(fits, route)
		}
	}
	if len(fits) != 1 {
		return config.Route{}, fmt.Errorf("sim must name one of the SIMs: %s; list_sims tells which of them can make calls", strings.Join(names, ", "))
	}
	return fits[0], nil
}

// run makes a call for an agent: it dials, and lets the assistant talk. ctx ends when somebody stops the call, and service
// when the program stops.
func (g *Gateway) run(ctx, service context.Context, e *errand) {
	// The agent can end the call too. Whatever happens, both sides hear how it went.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.withdrawn, cancel)()
	record := telegram.CallRecord{Language: g.cfg.Language, Outgoing: true, Number: e.task.Number, Outcome: telegram.Failed, Label: e.label}
	problem := ""
	postponed := false
	defer func() {
		if !postponed {
			if e.finish(ctx, record, problem) != agent.Canceled {
				g.tasks.Go(func() { g.deliver(e.user, telegram.FormatCallRecord(record)) }) // The agent may have another call to make.
			}
		}
		e.tell(!postponed)
	}()

	// Nobody is called before there is someone to talk to them.
	if err := g.ready(e.route.ICCID); err != nil {
		g.log.Warn("call for an agent: not possible now", "sim_suffix", suffix(e.route.ICCID), "error", err)
		record.Problem, problem = fmt.Sprintf(g.words().unavailable, g.cause(err)), err.Error()
		return
	}
	voice, language := g.cfg.Speaker(e.task.Language)
	talk, err := g.assistant.Start(ctx, assistant.Brief{Callee: e.task.Callee, Guide: &e.task.Guide,
		Voice: voice, Language: language, Owner: g.cfg.Language})
	switch {
	case err == nil:
	case ctx.Err() != nil && (service.Err() == nil || !e.scheduled()): // Somebody stopped the call meanwhile.
		return
	case e.scheduled():
		// It may work in a moment or when the program runs again, and launch knows when it is too late.
		g.log.Warn("assistant not started; the call for a later time has to wait", "error", err)
		postponed = true
		e.postpone()
		_ = g.keep(e)
		return
	default:
		g.log.Warn("assistant not started; no call is made", "error", err)
		record.Problem, problem = g.words().errandFailed, "nobody was called, because the AI that talks on calls did not start: "+err.Error()
		return
	}
	defer talk.Close()

	// Nobody can cancel the call from now on, and one that stayed in the file would be made again after a restart.
	if !e.dial() {
		return
	}
	if g.keep(e) != nil {
		record.Problem, problem = g.words().errandFailed, "the device could not note that the call is being made, so nobody was called"
		return
	}
	e.tell(true)

	// Dial. Who does not answer for long is not there.
	call := simbox.Call{ID: simbox.NewID(), ICCID: e.route.ICCID, Direction: simbox.Out, Number: e.task.Number, State: simbox.Dialing}
	end := sync.OnceFunc(func() { g.endCalls(ctx, call) })
	defer end()
	sound, outcome := g.reach(ctx, call, func(waiting context.Context) (simbox.Call, bool) {
		now, err := g.live.Wait(waiting, call.ID, simbox.Active, simbox.Ended)
		if errors.Is(err, context.DeadlineExceeded) {
			return simbox.Call{State: simbox.Ended}, true
		}
		return now, err == nil
	})
	if sound == nil {
		record.Outcome = outcome
		if outcome == telegram.Failed && ctx.Err() == nil {
			problem = "the call could not be placed; the log of the device has the details"
		}
		return
	}

	// Let the assistant do its task.
	e.talks(agent.Talking)
	d := &desk{g: g, call: call, user: e.user, label: e.label, errand: e, sound: sound, talk: talk, times: g.errand}
	g.converse(ctx, d, time.Duration(e.task.MaxMinutes)*time.Minute, end, &record)
	if d.brokeOff {
		problem = "the AI lost its connection during the call"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.call.Summary = d.summary
}

// tell says whether there was an assistant for the call, to whoever waits for that.
func (e *errand) tell(ready bool) {
	select {
	case e.ready <- ready:
	default: // It was told before.
	}
}

// finish tells the agent how its call went, by the record that the user gets, and returns the outcome.
func (e *errand) finish(ctx context.Context, record telegram.CallRecord, problem string) agent.Outcome {
	// Somebody who stopped the call is the reason for its end, unless the user ended a conversation of their own.
	outcome := agent.Failed
	stopped := ctx.Err() != nil
	switch record.Outcome {
	case telegram.Answered:
		outcome, stopped = agent.Answered, false
	case telegram.Assisted:
		outcome = agent.Answered
	case telegram.Missed:
		outcome, stopped = agent.NoAnswer, false
	default:
		if stopped {
			outcome = agent.HungUp
		}
	}
	switch {
	case !stopped || problem != "":
	case e.withdrawn.Err() != nil:
		problem = "the call was stopped with end_call"
	default:
		problem = "the owner stopped the call"
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.canceled {
		outcome, problem = agent.Canceled, ""
	}
	e.call.State, e.call.Outcome, e.call.Problem = agent.Ended, outcome, problem
	if !e.answered.IsZero() {
		e.call.Seconds = int(time.Since(e.answered).Round(time.Second) / time.Second)
	}
	close(e.over)
	return outcome
}
