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
	// maxOpen is how many calls for agents can wait for approval or go on, maxLater how many can be settled for a later
	// time, and maxAsked how many can be asked for within askedWithin, so that an agent that runs wild does not flood the
	// user.
	maxOpen     = 5
	maxLater    = 20
	maxAsked    = 10
	askedWithin = 10 * time.Minute
	// maxOver is how many calls for agents are remembered once they are over, for those who ask late.
	maxOver = 20
	// maxAhead is how far away the time of a call can be, and tooLate how long after it the call is still made when the line
	// is taken or the SIM cannot be used.
	maxAhead = 30 * 24 * time.Hour
	tooLate  = 10 * time.Minute
	// maxCallee and maxTask bound what an agent writes, in characters, so that the user sees all of it in one message.
	maxCallee = 80
	maxTask   = 1500
	// defaultMinutes and maxMinutes are how long a call for an agent may take. Gemini ends a connection after about 10,
	// which begin before the phone rings.
	defaultMinutes = 5
	maxMinutes     = 8
)

var (
	// errandNumber is a number that agents may call. Emergency numbers have up to three digits nearly everywhere, and
	// codes with * or # change settings of the SIM, such as where its calls are forwarded.
	errandNumber = regexp.MustCompile(`^(\+[0-9]{7,20}|[0-9]{4,20})$`)
	blankLines   = regexp.MustCompile(`\n\s*\n`)
)

// errand is a call that the assistant makes for an agent, from the request on.
type errand struct {
	id string
	// user decides about the call and is told of it: the one who would be rung for a call to the SIM.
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
	// message is the one with the request, in the user's chat.
	message int64
	// approved is set once the call is settled, unasked when the user did not have to approve it, and settled is when a
	// call for a later time was. answered is when the callee took the call.
	approved, unasked bool
	settled, answered time.Time
	// decided closes once the call does not wait for approval any more, and over once it has ended.
	decided, over chan struct{}
	// ready tells of a call for a later time whether there was an assistant to make it.
	ready chan bool
}

func newErrand(id string, user int64, route config.Route, label string, task agent.Task) *errand {
	e := &errand{id: id, user: user, route: route, label: label, task: task, asked: time.Now(),
		call:    agent.Call{ID: id, Number: task.Number, Callee: task.Callee, State: agent.Waiting, At: task.At},
		decided: make(chan struct{}), over: make(chan struct{}), ready: make(chan bool, 1)}
	e.withdrawn, e.withdraw = context.WithCancel(context.Background())
	return e
}

// scheduled reports whether the call has a time of its own, rather than being made once it is approved.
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

// approve lets a call wait for its time, unasked when the user does not have to approve it. It returns false when that was
// decided before.
func (e *errand) approve(unasked bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.call.State != agent.Waiting {
		return false
	}
	e.call.State, e.approved, e.unasked, e.settled = agent.Scheduled, true, unasked, time.Now()
	close(e.decided)
	return true
}

// justSettled reports whether the call was approved a moment ago.
func (e *errand) justSettled(moment time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.call.State == agent.Scheduled && !e.unasked && time.Since(e.settled) < moment
}

// begin makes a call go from a state to the phone, if start can take it there. in is false when it has left the state
// before.
func (e *errand) begin(from agent.State, start func() bool) (in, begun bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.call.State != from {
		return false, false
	}
	if !start() {
		return true, false
	}
	e.call.State, e.approved = agent.Calling, true
	if from == agent.Waiting {
		close(e.decided)
	}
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
	switch e.call.State {
	case agent.Waiting:
		close(e.decided)
	case agent.Scheduled:
	default:
		return false
	}
	e.call.State, e.call.Outcome, e.call.Problem = agent.Ended, outcome, problem
	close(e.over)
	return true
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
	open, later, asked := 0, 0, 0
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
	case open >= maxOpen:
		return fmt.Errorf("%d calls are not over yet; wait for the end of one with get_call, or end it with end_call", open)
	case later >= maxLater:
		return fmt.Errorf("%d calls for a later time are settled already; end one with end_call first", later)
	case asked >= maxAsked:
		return fmt.Errorf("the owner was asked %d times within %d minutes; ask again later", asked, askedWithin/time.Minute)
	}

	// Forget the oldest that is over.
	e.list = append(e.list, next)
	if len(e.list)-open-later > maxOver {
		i := slices.IndexFunc(e.list, func(e *errand) bool { return e.read().State == agent.Ended })
		e.list = slices.Delete(e.list, i, i+1)
	}
	return nil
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
	// Refuse what cannot be done before anybody is asked. A SIM that cannot be used now may be there at a later time.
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
	g.log.Info("an agent asks for a call", "sim_suffix", suffix(route.ICCID), "approval", !g.cfg.Agents.CallWithoutApproval, "scheduled", e.scheduled())

	// Without approval, the call begins at once or waits for its time.
	switch {
	case !g.cfg.Agents.CallWithoutApproval:
	case e.scheduled():
		e.approve(true)
	default:
		if _, begun := e.begin(agent.Waiting, func() bool { return g.submit(job{errand: e}) }); !begun {
			e.refuse(agent.Withdrawn, "")
			return agent.Call{}, errors.New("the owner is on another call; try again later")
		}
		text, _ := g.notice(e)
		g.later(ctx, user, text)
		return e.read(), nil
	}

	// A call at a later time must not be forgotten when the program starts again.
	if g.keep(e) != nil {
		e.refuse(agent.Withdrawn, "")
		return agent.Call{}, errors.New("calls for a later time cannot be kept on this device; its log has the details")
	}

	// Ask the user now, whenever the call is to be made, or tell them how to stop it.
	shown := e.read().State
	if !g.ask(ctx, e) && e.refuse(agent.Withdrawn, "") {
		_ = g.keep(e)
		return agent.Call{}, errors.New("the owner could not be asked, because the message to them did not get through; try again later")
	}
	g.tasks.Go(func() { g.attend(e, shown) })
	return e.read(), nil
}

// ask sends the user the request, or what they are told instead. It returns false when that did not get through.
func (g *Gateway) ask(ctx context.Context, e *errand) bool {
	text, keyboard := g.notice(e)
	message := g.sendWith(ctx, e.user, text, keyboard)
	e.mu.Lock()
	e.message = message
	e.mu.Unlock()
	_ = g.keep(e)
	return message != 0
}

// resume goes on with a call for a later time after the program was started again.
func (g *Gateway) resume(e *errand) {
	shown := e.read().State
	e.mu.Lock()
	asked := e.message != 0
	e.mu.Unlock()
	switch {
	case shown == agent.Ended:
		g.missed(e)
		g.show(e)
		return
	case !asked && !g.ask(context.Background(), e):
		// Without the message nobody can approve the call. It is tried again the next time, or expires.
		g.log.Warn("the request for a call at a later time did not reach the user")
	}
	g.attend(e, shown)
}

// missed tells the user that a call for a later time is not made. They count on it, so they get more than a change of an
// old message.
func (g *Gateway) missed(e *errand) {
	parts := telegram.FormatCallRecord(telegram.CallRecord{Language: g.cfg.Language, Outgoing: true,
		Number: e.task.Number, Outcome: telegram.Failed, Label: e.label, Problem: g.words().errandMissed})
	g.tasks.Go(func() { g.deliver(e.user, parts) })
}

// notice is the text of the message with the request, and its buttons, as they are now.
func (g *Gateway) notice(e *errand) (string, telegram.Keyboard) {
	e.mu.Lock()
	call, approved := e.call, e.approved
	e.mu.Unlock()
	w := g.words()
	request := telegram.FormatCallRequest(telegram.CallRequest{Language: g.cfg.Language, Label: e.label, Number: e.task.Number,
		Callee: e.task.Callee, Task: e.task.Task, At: e.task.At, Minutes: e.task.MaxMinutes, Spoken: e.task.Language})
	verdict := w.errandBegun
	var keyboard telegram.Keyboard
	switch {
	case call.State == agent.Waiting && e.scheduled():
		verdict, keyboard = fmt.Sprintf(w.errandAskLater, g.elapsed(time.Until(e.task.At))), telegram.ApprovalButtons(g.cfg.Language, e.id)
	case call.State == agent.Waiting:
		verdict, keyboard = fmt.Sprintf(w.errandAsk, int(g.approval/time.Minute)), telegram.ApprovalButtons(g.cfg.Language, e.id)
	case call.State == agent.Scheduled:
		verdict, keyboard = w.errandScheduled, telegram.CancelButton(g.cfg.Language, e.id)
	case call.Outcome == agent.Declined && approved:
		verdict = w.errandCanceled
	case call.Outcome == agent.Declined:
		verdict = w.errandDeclined
	case call.Outcome == agent.Expired && e.scheduled():
		verdict = w.errandExpiredLater
	case call.Outcome == agent.Expired:
		verdict = fmt.Sprintf(w.errandExpired, int(g.approval/time.Minute))
	case call.Outcome == agent.Withdrawn:
		verdict = w.errandWithdrawn
	case call.Outcome == agent.Missed:
		verdict = w.errandMissed
	}
	return request + "\n\n" + verdict, keyboard
}

// show brings the message with the request up to date.
func (g *Gateway) show(e *errand) {
	e.mu.Lock()
	message := e.message
	e.mu.Unlock()
	text, keyboard := g.notice(e)
	g.replace(context.Background(), e.user, message, text, keyboard)
}

// attend sees a request through until the call begins or is refused. shown is the state that the user's message tells.
func (g *Gateway) attend(e *errand, shown agent.State) {
	// The user decides with a button, which decide hears of, as long as the call can still be made.
	ctx, cancel := context.WithCancel(e.withdrawn)
	defer cancel()
	if shown == agent.Waiting {
		end := e.asked.Add(g.approval)
		if e.scheduled() {
			end = e.task.At
		}
		select {
		case <-e.decided:
		case <-g.alarm(ctx, end):
			e.refuse(agent.Expired, "")
		case <-e.withdrawn.Done():
			e.refuse(agent.Withdrawn, "")
		case <-g.stopped:
			return
		}
		_ = g.keep(e)
		g.show(e)
	}
	if e.read().State != agent.Scheduled {
		return
	}

	// Wait for the time of the call.
	select {
	case <-g.alarm(ctx, e.task.At):
	case <-e.over:
	case <-e.withdrawn.Done():
	case <-g.stopped:
		return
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
	in, begun := e.begin(agent.Scheduled, func() bool { return g.submit(job{errand: e}) })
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

// decide takes the user's decision on a call for an agent, and returns the text to show briefly.
func (g *Gateway) decide(user int64, id string, approved bool) string {
	// A request of before a restart, or one that was decided, leaves nothing to decide.
	e := g.errands.find(id)
	if e == nil || e.user != user {
		return g.words().errandOver
	}
	defer func() { _ = g.keep(e) }()
	if !approved && e.justSettled(g.doubleTap) {
		return g.words().errandScheduled // The second half of a double tap, on the button that took the place of the first.
	}
	if !approved {
		if !e.refuse(agent.Declined, "") {
			return g.words().errandOver
		}
		return ""
	}
	if e.scheduled() {
		if !e.approve(false) {
			return g.words().errandOver
		}
		return ""
	}

	// The call begins at once, or the user approves it again once their other call is over.
	in, begun := e.begin(agent.Waiting, func() bool { return g.submit(job{errand: e}) })
	switch {
	case !in:
		return g.words().errandOver
	case !begun:
		return g.words().busy
	}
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

// visible removes the characters that do not show: the user approves what they see, so nothing else may reach the AI.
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
	task.Task = blankLines.ReplaceAllString(strings.TrimSpace(visible(task.Task)), "\n\n")
	if task.MaxMinutes == 0 {
		task.MaxMinutes = defaultMinutes
	}
	switch {
	case !errandNumber.MatchString(task.Number):
		return task, errors.New("number must be a phone number such as +6591234567; emergency numbers and service codes are refused")
	case task.Callee == "" || utf8.RuneCountInString(task.Callee) > maxCallee:
		return task, fmt.Errorf("callee must say who is called in at most %d characters", maxCallee)
	case task.Task == "" || utf8.RuneCountInString(task.Task) > maxTask:
		return task, fmt.Errorf("task must say what to do on the call in at most %d characters", maxTask)
	case task.Language != "" && task.Language != config.LanguageChinese && task.Language != config.LanguageEnglish:
		return task, fmt.Errorf("language must be %s or %s", config.LanguageChinese, config.LanguageEnglish)
	case task.MaxMinutes < 1 || task.MaxMinutes > maxMinutes:
		return task, fmt.Errorf("max_minutes must be between 1 and %d", maxMinutes)
	case !task.At.IsZero() && (task.At.Before(now) || task.At.Sub(now) > maxAhead):
		return task, fmt.Errorf("at must be a time within the next %d days; the clock of the program shows %s. Leave it out for a call at once",
			maxAhead/(24*time.Hour), now.In(task.At.Location()).Format(time.RFC3339))
	}
	return task, nil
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

// run makes a call for an agent: it dials, and lets the assistant talk.
func (g *Gateway) run(ctx context.Context, e *errand) {
	// The agent can end the call too. Whatever happens, both sides hear how it went.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.withdrawn, cancel)()
	record := telegram.CallRecord{Language: g.cfg.Language, Outgoing: true, Number: e.task.Number, Outcome: telegram.Failed, Label: e.label}
	problem := ""
	postponed := false
	defer func() {
		if !postponed {
			g.tasks.Go(func() { g.deliver(e.user, telegram.FormatCallRecord(record)) }) // The agent may have another call to make.
			e.finish(ctx, record, problem)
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
	talk, err := g.assistant.Start(ctx, assistant.Brief{Text: e.task.Callee + "\n\n" + e.task.Task, Outgoing: true, Voice: voice, Language: language})
	switch {
	case err == nil:
	case ctx.Err() != nil: // Somebody stopped the call meanwhile.
		return
	case e.scheduled():
		// It may work in a moment, and launch knows when it is too late.
		g.log.Warn("assistant not started; the call for a later time has to wait", "error", err)
		postponed = true
		e.postpone()
		_ = g.keep(e)
		return
	default:
		g.log.Warn("assistant not started; no call is made", "error", err)
		record.Problem, problem = g.words().errandFailed, "the AI that talks on calls could not be reached, so nobody was called"
		return
	}
	defer talk.Close()

	// A call that stayed in the file would be made again after a restart.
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

// finish tells the agent how its call went, by the record that the user gets.
func (e *errand) finish(ctx context.Context, record telegram.CallRecord, problem string) {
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
	e.call.State, e.call.Outcome, e.call.Problem = agent.Ended, outcome, problem
	if !e.answered.IsZero() {
		e.call.Seconds = int(time.Since(e.answered).Round(time.Second) / time.Second)
	}
	close(e.over)
}
