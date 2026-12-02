package bot

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/EugenSleptsov/hoarder/internal/sqlstore"
)

// answerLow repeats the same low stock answer: no closed packages, a quarter
// left, and "replenished / don't remember" when the history step appears.
func (h *harness) answerLow(name, level string) {
	h.t.Helper()
	h.command("/items")
	h.press(name)
	h.press("Нет")
	h.press(level)
	if msg := h.wire.snapshot(); strings.Contains(msg.Text, "были пополнения") {
		h.press("Пополняли / не помню")
	}
}

func (h *harness) intent(id string) (intent, bool) {
	h.t.Helper()
	var in intent
	e := h.db.Transaction(testContext, func(tx *sqlstore.Tx) error { return tx.Get(testContext, "intent", id, &in) })
	if errors.Is(e, sqlstore.ErrNotFound) {
		return in, false
	}
	if e != nil {
		h.t.Fatal(e)
	}
	return in, true
}

// lowItem adds an item whose recommendation opens at once and whose model
// deadline is always already due, so only the repeat spacing can delay it.
func lowItem(t *testing.T) (*harness, string) {
	h := newHarness(t)
	h.add("Соль", true, "Нет", "25%")
	id := h.state("Соль").Config.ID
	if in, open := h.intent(id); !open || in.Repeats != 0 || in.AnsweredAt.IsZero() {
		t.Fatal("recommendation not opened by the first answer", in, open)
	}
	return h, id
}

func TestUnchangedAnswersWhileShoppingSpaceQuestionsByDoubling(t *testing.T) {
	h, id := lowItem(t)
	other := "Бумага"
	h.add(other, true, "Две", "Полная")
	otherPlan := h.plan(h.state(other).Config.ID)
	start := h.now
	// The first answer only opens the recommendation; the next unchanged
	// answers wait 2, 4 and 8 local days after the answer, at the daily slot.
	for i, wait := range []int{2, 4, 8} {
		if i == 0 {
			h.now = start.Add(24 * time.Hour)
		} else {
			h.now = h.plan(id).SendAt.Add(10 * time.Minute)
		}
		answered := h.now
		h.answerLow("Соль", "25%")
		in, open := h.intent(id)
		if !open || in.Repeats != i+1 {
			t.Fatal("repeat not counted", i, in, open)
		}
		plan := h.plan(id)
		want, err := h.service.daily.AfterDays(answered, wait)
		if err != nil {
			t.Fatal(err)
		}
		if !plan.RepeatDeferred || !plan.SendAt.Equal(want) || !plan.DeadlineUnmet || !plan.RequestedDeadline.Before(plan.SendAt) {
			t.Fatal("question not spaced", wait, plan, want)
		}
		if !strings.Contains(h.wire.snapshot().Text, "спрошу реже") {
			t.Fatal("deferral not explained", h.wire.snapshot().Text)
		}
		// The persisted date is not re-planned by a tick before it.
		h.now = want.Add(-time.Hour)
		if err := h.service.Tick(testContext, h.now); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(plan, h.plan(id)) {
			t.Fatal("tick re-planned a deferred question")
		}
	}
	if !reflect.DeepEqual(otherPlan, h.plan(h.state(other).Config.ID)) {
		t.Fatal("another item's plan changed")
	}
	// The item stays recommended; the reserve never grows.
	if state := h.state("Соль"); state.Config.ReserveUnits != 1 {
		t.Fatal(state.Config)
	}
	h.command("/shopping")
	if !strings.Contains(h.wire.snapshot().Text, "Соль") {
		t.Fatal("deferred item left the shopping list", h.wire.snapshot().Text)
	}
}

func TestHigherAnswerOrDeliveryStartsSpacingOver(t *testing.T) {
	h, id := lowItem(t)
	h.now = h.now.Add(24 * time.Hour)
	h.answerLow("Соль", "25%")
	if in, _ := h.intent(id); in.Repeats != 1 {
		t.Fatal(in)
	}
	h.now = h.now.Add(2 * 24 * time.Hour)
	h.answerLow("Соль", "50%")
	in, open := h.intent(id)
	if !open {
		t.Fatal("a still-low item should stay recommended")
	}
	if in.Repeats != 0 || h.plan(id).RepeatDeferred {
		t.Fatal("higher answer did not reset spacing", in, h.plan(id))
	}
	h.now = h.now.Add(24 * time.Hour)
	h.answerLow("Соль", "50%")
	if in, _ = h.intent(id); in.Repeats != 1 {
		t.Fatal(in)
	}
	units := 0.5
	h.now = h.now.Add(time.Hour)
	results, err := h.service.RecordDelivery(testContext, Delivery{Shop: "knuspr", OrderID: "o1", DeliveredAt: h.now.Add(-time.Minute),
		Lines: []DeliveryLine{{ItemID: id, Units: &units}}}, h.now)
	if err != nil || results[0].Status != "recorded" {
		t.Fatal(results, err)
	}
	if in, open = h.intent(id); open && (in.Repeats != 0 || !in.AnsweredAt.IsZero()) {
		t.Fatal("delivery did not reset spacing", in)
	}
	if h.plan(id).RepeatDeferred {
		t.Fatal("delivery left the question deferred", h.plan(id))
	}
}

func TestUnknownCountsOnlyWhileRecommended(t *testing.T) {
	h, id := lowItem(t)
	h.now = h.now.Add(24 * time.Hour)
	h.command("/items")
	h.press("Соль")
	h.press("Не знаю / не смотрел")
	if in, _ := h.intent(id); in.Repeats != 1 || !h.plan(id).RepeatDeferred {
		t.Fatal("unknown did not space the repeat", in, h.plan(id))
	}

	// Without a recommendation "don't know" keeps the old behaviour.
	h.add("Паста", true, "Две", "Полная")
	pasta := h.state("Паста").Config.ID
	h.now = h.now.Add(24 * time.Hour)
	h.command("/items")
	h.press("Паста")
	h.press("Не знаю / не смотрел")
	if _, open := h.intent(pasta); open || h.plan(pasta).RepeatDeferred {
		t.Fatal("unknown opened a recommendation or deferred a question")
	}
}
