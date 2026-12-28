package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/telegram"
)

// simWatch is what is known about a SIM that should be receiving.
type simWatch struct {
	// since is when it stopped, zero while it receives.
	since time.Time
	// told holds the recipients who know that it does not receive.
	told map[string]bool
	// number is the SIM's own number, as last read, to name it by when its modem is gone.
	number string
}

// watchSIMs tells the recipients of a SIM when it has not been able to receive for a while, and when it can
// again. Nothing else would: a missing SMS looks like one that was never sent.
func (g *Gateway) watchSIMs(ctx context.Context) {
	watched := make(map[string]*simWatch, len(g.cfg.Routes))
	for {
		g.checkSIMs(ctx, watched, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(g.watchEvery):
		}
	}
}

func (g *Gateway) checkSIMs(ctx context.Context, watched map[string]*simWatch, now time.Time) {
	state, known := g.live.State()
	if !known {
		return // The box tells within seconds, also when it finds nothing.
	}
	for _, route := range g.cfg.Routes {
		sim := watched[route.ICCID]
		if sim == nil {
			sim = &simWatch{told: map[string]bool{}}
			watched[route.ICCID] = sim
		}

		// Find out why it does not receive, if so.
		card, found := g.live.SIM(route.ICCID)
		problem := ""
		switch {
		case state.Problem == simbox.ProblemLink:
			problem = g.words().noLink
		case state.Problem != "":
			problem = g.words().seeLog
		case !found:
			problem = g.words().noModem
		case !card.Online:
			problem = g.words().noNetwork
		}
		sim.number = cmp.Or(card.Number, sim.number)

		// Tell each recipient of a loss that lasts, and those of its end; what could not be sent is tried again
		// next time.
		label := route.Label(g.cfg.Language, sim.number)
		switch {
		case problem == "":
			sim.since = time.Time{}
			for chat := range sim.told {
				if g.tell(ctx, chat, fmt.Sprintf(g.words().simBack, label)) {
					g.log.Info("recipient told that a SIM receives again", "sim_suffix", suffix(route.ICCID))
					delete(sim.told, chat)
				}
			}
		case sim.since.IsZero():
			sim.since = now
		case now.Sub(sim.since) >= g.simLost:
			for _, chat := range route.Recipients {
				if !sim.told[chat] && g.tell(ctx, chat, fmt.Sprintf(g.words().simLost, label, int(g.simLost/time.Minute), problem)) {
					g.log.Warn("recipient told that a SIM cannot receive", "sim_suffix", suffix(route.ICCID), "problem", problem)
					sim.told[chat] = true
				}
			}
		}
	}
}

// tell sends a text to a recipient and reports whether that is done with: it got through, or Telegram refuses
// the recipient, who may have blocked the bot.
func (g *Gateway) tell(ctx context.Context, chat, text string) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := g.chat.Send(ctx, chat, text, nil)
	if err != nil {
		g.log.Warn("notice about a SIM not sent", "error", err)
	}
	var refused *telegram.Error
	return err == nil || errors.As(err, &refused) && refused.Permanent
}
