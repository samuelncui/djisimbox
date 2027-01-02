package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/samuelncui/djisimbox/internal/agent"
	"github.com/samuelncui/djisimbox/internal/atomicfile"
	"github.com/samuelncui/djisimbox/internal/config"
)

// appointment is a call for a later time as the file has it. The program starts again whenever a modem is plugged in or
// out, and must still make the calls that were settled.
type appointment struct {
	ID    string `json:"id"`
	User  int64  `json:"user"`
	ICCID string `json:"iccid"`
	Label string `json:"label"`
	// Message is 0 while the user has not been told.
	Message int64      `json:"message,omitempty"`
	Task    agent.Task `json:"task"`
}

// appointmentsPath is next to the login of the phone-call account, the other file that the service keeps.
func appointmentsPath(cfg *config.Config) string {
	return filepath.Join(filepath.Dir(cfg.SessionFile), "calls.json")
}

// keep writes the file again after a change to an errand that belongs there.
func (g *Gateway) keep(e *errand) error {
	if !e.scheduled() {
		return nil
	}
	err := g.saveErrands()
	if err != nil {
		g.log.Error("the calls for a later time cannot be kept on disk", "error", err)
	}
	return err
}

// saveErrands writes the calls that wait for their time, or removes the file when there are none.
func (g *Gateway) saveErrands() error {
	// The lock also keeps an older list from replacing a newer one.
	g.errands.mu.Lock()
	defer g.errands.mu.Unlock()
	var waiting []appointment
	for _, e := range g.errands.list {
		e.mu.Lock()
		if e.scheduled() && e.call.State == agent.Scheduled {
			waiting = append(waiting, appointment{ID: e.id, User: e.user, ICCID: e.route.ICCID, Label: e.label, Message: e.message, Task: e.task})
		}
		e.mu.Unlock()
	}
	if len(waiting) == 0 {
		return atomicfile.Remove(g.errands.path)
	}
	data, err := json.Marshal(waiting)
	if err != nil {
		return err
	}
	return atomicfile.Write(g.errands.path, data, -1, -1)
}

// loadErrands takes up the calls that waited for their time when the program stopped, for Run to attend to. One that the
// configuration does not allow any more is over, which Run tells the user.
func (g *Gateway) loadErrands() error {
	// Most programs have none.
	data, err := os.ReadFile(g.errands.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var waiting []appointment
	if err := json.Unmarshal(data, &waiting); err != nil {
		return fmt.Errorf("read %s: %w", g.errands.path, err)
	}

	for _, a := range waiting {
		route, known := g.cfg.Route(a.ICCID)
		e := newErrand(a.ID, a.User, route, a.Label, a.Task)
		e.message, e.asked = a.Message, time.Time{} // It does not count as a new request.
		g.errands.list = append(g.errands.list, e)
		if !known || route.CallsOff() || a.Task.Guide.Goal == "" || route.Recipients[0] != strconv.FormatInt(a.User, 10) {
			// The SIM is somebody else's now, or nobody calls from it, or an earlier version wrote the file.
			e.route.ICCID = a.ICCID
			e.refuse(agent.Missed, "the configuration or the version of the program has changed")
		}
	}
	return g.saveErrands()
}
