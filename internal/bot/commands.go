package bot

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/EugenSleptsov/hoarder/internal/dialog"
	"github.com/EugenSleptsov/hoarder/internal/item"
	"github.com/EugenSleptsov/hoarder/internal/sqlstore"
)

// command handles text from the owner or a family member in their own chat.
// Pending text inputs belong to that chat only.
func (s *Service) command(ctx context.Context, tx *sqlstore.Tx, chat int64, text string, now time.Time) error {
	text = strings.TrimSpace(text)
	at := place{Chat: chat}
	r, prompt, renaming, e := s.activeRename(ctx, tx, chat)
	if e != nil {
		return e
	}
	if renaming {
		if !strings.HasPrefix(text, "/") {
			return s.finishRename(ctx, tx, chat, r, prompt, text, now)
		}
		// Any command closes the prompt, so a later message is never taken as a name.
		if e = s.dropRename(ctx, tx, chat, now); e != nil {
			return e
		}
		if text == "/cancel" {
			return s.note(ctx, tx, "Переименование отменено, название прежнее.", nil, at, now)
		}
	}
	if code, found := strings.CutPrefix(text, "/start "); found {
		return s.knownInvite(ctx, tx, at, strings.TrimSpace(code), now)
	}
	if text == "/start" || text == "/items" {
		return s.menu(ctx, tx, "all", 0, nil, at, now)
	}
	if text == "/manage" {
		return s.menu(ctx, tx, "manage", 0, nil, at, now)
	}
	if text == "/archive" {
		return s.menu(ctx, tx, "archive", 0, nil, at, now)
	}
	if text == "/today" {
		return s.menu(ctx, tx, "due", 0, nil, at, now)
	}
	if text == "/shopping" {
		return s.menu(ctx, tx, "shop", 0, nil, at, now)
	}
	if text == "/family" {
		return s.familyScreen(ctx, tx, at, "", now)
	}
	if text == "/cancel" {
		return s.cancelAdding(ctx, tx, at, now)
	}
	name := ""
	if strings.HasPrefix(text, "/add ") {
		name = strings.TrimSpace(strings.TrimPrefix(text, "/add "))
	} else {
		var awaiting bool
		e := tx.Get(ctx, "runtime", inputKey("awaiting_name", chat), &awaiting)
		if e != nil && !errors.Is(e, sqlstore.ErrNotFound) {
			return e
		}
		if awaiting && !strings.HasPrefix(text, "/") {
			name = text
		}
	}
	if text == "/add" {
		return s.beginAdding(ctx, tx, at, now)
	}
	if name == "" {
		return s.note(ctx, tx, "Команды: /items, /today, /shopping, /add, /manage, /archive, /family. Ответы — кнопками.", nil, at, now)
	}
	return s.beginNames(ctx, tx, name, at, now)
}

// saveNewDialog makes d the item's only open question. A question already open
// for the item, in any chat, is retired: the newest one wins.
func (s *Service) saveNewDialog(ctx context.Context, tx *sqlstore.Tx, d dialog.State, at place, now time.Time) error {
	if err := s.invalidateQuestion(ctx, tx, d.ItemID, now); err != nil {
		return err
	}
	v := screen{ID: d.ID, Dialog: &d, MessageID: at.Message, ChatID: at.Chat, ExpiresAt: now.Add(7 * 24 * time.Hour)}
	if e := tx.Insert(ctx, "screen", v.ID, v); e != nil {
		return e
	}
	if e := tx.Put(ctx, "active", d.ItemID, d.ID); e != nil {
		return e
	}
	return s.queue(ctx, tx, v.ID, now, false, "")
}
func (s *Service) beginCheck(ctx context.Context, tx *sqlstore.Tx, id string, bought bool, at place, now time.Time) error {
	current, e := tx.LoadItem(ctx, id)
	if e != nil {
		return e
	}
	if current.Archived {
		return s.note(ctx, tx, "Предмет в архиве. Восстановите его через /archive.", nil, at, now)
	}
	dialogID, e := opaqueID()
	if e != nil {
		return e
	}
	history, since := current.Anchor.At, current.AsOf
	if bought {
		history = time.Time{}
		since = time.Time{}
	}
	d, e := dialog.New(dialogID, id, current.Config.Name, false, current.Config.WithReserve, current.Revision, history, since)
	if e != nil {
		return e
	}
	d.Scale = int(math.Ceil(current.Config.FullSet() + current.Config.ReserveUnits))
	return s.saveNewDialog(ctx, tx, d, at, now)
}

func (s *Service) finish(ctx context.Context, tx *sqlstore.Tx, v *screen, now time.Time) error {
	d := *v.Dialog
	v.Text = d.Text()
	v.Actions = nil // A finished answer is a receipt, not another keyboard.
	v.Text += "\n/items — предметы · /add — добавить · /today — вопросы"
	if d.Cancelled {
		return nil
	}
	var state item.State
	var e error
	if d.Creating {
		states, err := tx.Items(ctx)
		if err != nil {
			return err
		}
		for _, existing := range states {
			if strings.EqualFold(existing.Config.Name, d.Name) {
				v.Text = "Предмет с таким названием уже существует. Дубликат не создан.\n/items · /archive"
				return nil
			}
		}
		reserve := 0.0
		if d.WithReserve {
			reserve = 1
		}
		cfg := item.Config{ID: d.ItemID, Name: d.Name, WithReserve: d.WithReserve, ReserveUnits: reserve, LeadDays: 3, MaxCheckDays: 90}
		if d.SetUnits > 1 {
			cfg.ReserveUnits = float64(d.ReserveUnits)
			cfg = cfg.WithFullSet(float64(d.SetUnits))
		}
		state, e = item.New(cfg, item.Interval{Low: d.Low, High: d.High}, item.Interval{Low: .5 / d.DurationDays, High: 1.5 / d.DurationDays}, d.ObservedAt)
		if e == nil {
			e = tx.CreateItem(ctx, state)
		}
	} else {
		event := item.Event{ID: "dialog:" + d.ID, ItemID: d.ItemID, Kind: item.Snapshot, At: d.ObservedAt, Quantity: item.Interval{Low: d.Low, High: d.High}, HistoryComplete: d.HistoryComplete}
		if d.Unknown {
			event.Kind = item.Unknown
			event.Quantity = item.Interval{}
			event.HistoryComplete = false
		}
		if d.Unused {
			event.Kind = item.NoUse
			event.Quantity = item.Interval{}
			event.From = d.NoUseSince
		}
		state, e = tx.ApplyEvent(ctx, event, d.ItemRevision)
	}
	if e != nil {
		return e
	}
	// The recommendation goes first: its repeat count spaces the next question.
	why := stockAnswer
	if d.Unknown {
		why = unknownAnswer
	}
	needed, e := s.updateIntent(ctx, tx, state, now, why)
	if e != nil {
		return e
	}
	// Replan only this changed item; keep unresolved physical deadlines visible.
	plan, e := s.planItem(ctx, tx, state, now)
	if e != nil {
		return e
	}
	if e = tx.SaveQuestion(ctx, plan); e != nil {
		return e
	}
	if state.Paused {
		v.Text += "\nОпросы приостановлены. Остаток обновлён, но уведомления не включены."
	} else {
		v.Text += "\nСледующий опрос: " + plan.LocalDate + " (" + s.cfg.Zone + ")."
		if plan.RepeatDeferred {
			v.Text += " Предмет уже в списке покупок, поэтому без пополнения спрошу реже."
		}
	}
	if !d.Unknown {
		if needed && !state.Paused {
			v.Text += "\nДобавлено в список покупок. Это рекомендация, а не заказ."
		}
		if needed && state.Paused {
			v.Text += "\nРекомендация пополнить сохранена, но скрыта из списка покупок на время паузы."
		}
	}
	return nil
}

func (s *Service) Offset(ctx context.Context) (int64, error) {
	var n int64
	e := s.db.Transaction(ctx, func(tx *sqlstore.Tx) error { var e error; n, e = tx.Offset(ctx); return e })
	return n, e
}

func (s *Service) note(ctx context.Context, tx *sqlstore.Tx, text string, actions []action, at place, now time.Time) error {
	id, e := opaqueID()
	if e != nil {
		return e
	}
	v := screen{ID: id, Text: text, Actions: actions, MessageID: at.Message, ChatID: at.Chat, ExpiresAt: now.Add(7 * 24 * time.Hour)}
	if e = tx.Insert(ctx, "screen", id, v); e != nil {
		return e
	}
	return s.queue(ctx, tx, id, now, false, "")
}
