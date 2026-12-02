package bot

import (
	"context"
	"errors"
	"time"

	"github.com/EugenSleptsov/hoarder/internal/app"
	"github.com/EugenSleptsov/hoarder/internal/forecast"
	"github.com/EugenSleptsov/hoarder/internal/item"
	"github.com/EugenSleptsov/hoarder/internal/sqlstore"
)

// recommends applies the shopping-list rule to one item at one moment.
func recommends(state item.State, at time.Time) (bool, forecast.Decision, error) {
	decision, err := (forecast.Baseline{}).Predict(state, at)
	if err != nil {
		return false, decision, err
	}
	return decision.Stock.Mid() <= state.Config.ReserveUnits || decision.PossibleShortageBeforePurchase, decision, nil
}

// change says what produced the item state passed to updateIntent.
type change int

const (
	settingsChange change = iota // settings or resume: not an answer
	stockAnswer                  // a stock, no-use or "don't know" answer
	unknownAnswer                // "don't know": no stock evidence at all
	deliveryAdded                // a recorded delivery
)

// updateIntent reconciles a recommendation only. It never records a purchase,
// creates a physical observation or touches another item's plan.
//
// While the recommendation stays open, every answer that shows no
// replenishment counts as a repeat; planItem spaces the next question by it.
// A higher answer than the last one or a recorded delivery starts over.
func (s *Service) updateIntent(ctx context.Context, tx *sqlstore.Tx, state item.State, now time.Time, why change) (bool, error) {
	var previous intent
	err := tx.Get(ctx, "intent", state.Config.ID, &previous)
	open := err == nil
	if err != nil && !errors.Is(err, sqlstore.ErrNotFound) {
		return false, err
	}
	if why == unknownAnswer {
		// "Don't know" neither opens nor closes a recommendation.
		if !open {
			return false, nil
		}
		previous.Repeats++
		previous.AnsweredAt = now
		return true, tx.Put(ctx, "intent", state.Config.ID, previous)
	}
	needed, _, err := recommends(state, now)
	if err != nil {
		return false, err
	}
	if !needed {
		return false, tx.Delete(ctx, "intent", state.Config.ID)
	}
	stock := state.Stock.Mid()
	if !open {
		next := intent{ItemID: state.Config.ID, OpenedAt: now}
		if why == stockAnswer {
			next.AnsweredAt, next.Answered = now, stock
		}
		return true, tx.Insert(ctx, "intent", state.Config.ID, next)
	}
	next := previous
	switch why {
	case deliveryAdded:
		next.Repeats, next.AnsweredAt, next.Answered = 0, time.Time{}, 0
	case stockAnswer:
		if !previous.AnsweredAt.IsZero() && stock > previous.Answered {
			next.Repeats = 0
		} else if !previous.AnsweredAt.IsZero() {
			next.Repeats++
		}
		next.AnsweredAt, next.Answered = now, stock
	}
	if next == previous {
		return true, nil
	}
	return true, tx.Put(ctx, "intent", state.Config.ID, next)
}

// planItem replans one item. Repeats of its own open recommendation push the
// next question 2, 4, 8... days past the last answer; nothing else does.
func (s *Service) planItem(ctx context.Context, tx *sqlstore.Tx, state item.State, now time.Time) (app.QuestionPlan, error) {
	var notBefore time.Time
	var in intent
	err := tx.Get(ctx, "intent", state.Config.ID, &in)
	switch {
	case errors.Is(err, sqlstore.ErrNotFound):
	case err != nil:
		return app.QuestionPlan{}, err
	case in.Repeats > 0 && !in.AnsweredAt.IsZero():
		notBefore, err = s.daily.AfterDays(in.AnsweredAt, app.RepeatDays(in.Repeats, state.Config.MaxCheckDays))
		if err != nil {
			return app.QuestionPlan{}, err
		}
	}
	return app.PlanItemAfter(state, forecast.Baseline{}, s.daily, now.Add(time.Second), notBefore)
}
