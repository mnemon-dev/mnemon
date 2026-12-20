package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// ErrStepAborted signals an abrupt step interruption (e.g. simulated crash
// after ops_steps reaches 'prepared' before receipt settlement). Callers must
// neither release the Budget hold nor overwrite prior snapshots.
var ErrStepAborted = errors.New("operation step aborted before receipt")

// StepHold binds a pre-reserved Budget attempt ID to an external step so that
// Provider's first HTTP attempt adopts the step's durable reservation rather
// than double-reserving against the account cap.
type StepHold struct {
	Kind     string
	HoldID   string
	HoldIDs  []string
	Reserved float64
	Currency string

	mu              sync.Mutex
	claimed         bool
	currentReserved float64
	currentHandled  bool
	currentReleased bool
	settledAttempts int
	settledCost     float64
	unknown         bool
}

type stepHoldKey struct{}

// WithStepHold attaches h to ctx for the duration of one operation step.
func WithStepHold(ctx context.Context, h *StepHold) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, stepHoldKey{}, h)
}

// StepHoldFrom extracts any StepHold attached to ctx.
func StepHoldFrom(ctx context.Context) *StepHold {
	h, _ := ctx.Value(stepHoldKey{}).(*StepHold)
	return h
}

func (h *StepHold) claim(kind string) bool {
	if h == nil || h.Kind != kind {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.claimed {
		return false
	}
	h.claimed = true
	return true
}

func (h *StepHold) rebind(kind, holdID string, reserved float64) {
	if h == nil || h.Kind != kind {
		return
	}
	h.mu.Lock()
	h.claimed = true
	h.HoldID = holdID
	if holdID != "" {
		h.HoldIDs = append(h.HoldIDs, holdID)
	}
	h.currentReserved = reserved
	h.Reserved += reserved
	h.currentHandled = false
	h.currentReleased = false
	h.mu.Unlock()
}

func (h *StepHold) recordSettled(cost float64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.currentHandled = true
	h.currentReleased = false
	h.settledAttempts++
	h.settledCost += cost
	h.mu.Unlock()
}

func (h *StepHold) recordReleased() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.currentHandled = true
	h.currentReleased = true
	h.mu.Unlock()
}

func (h *StepHold) recordUnknown(cost float64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.currentHandled = true
	h.currentReleased = false
	h.unknown = true
	h.settledCost += cost
	h.mu.Unlock()
}

// CurrentReserved returns the reservation bound to the currently active attempt.
func (h *StepHold) CurrentReserved() float64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.currentReserved > 0 {
		return h.currentReserved
	}
	return h.Reserved
}

// TotalReserved returns the cumulative budget reserved across all attempts of this step.
func (h *StepHold) TotalReserved() float64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.Reserved
}

// LedgerHoldID returns the comma-separated budget attempt IDs associated with this step.
func (h *StepHold) LedgerHoldID() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.HoldIDs) > 0 {
		return strings.Join(h.HoldIDs, ",")
	}
	return h.HoldID
}

// Resolution reports how an underlying Provider resolved this hold during HTTP execution.
func (h *StepHold) Resolution() (handled bool, released bool, unknown bool, settledCost float64) {
	if h == nil {
		return false, false, false, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	handled = h.currentHandled || h.settledAttempts > 0 || h.unknown
	released = h.currentReleased && h.settledAttempts == 0 && !h.unknown
	return handled, released, h.unknown, h.settledCost
}

// ProviderResolution reports whether an underlying Provider already settled or
// released this hold during HTTP execution, along with its settled cost.
func (h *StepHold) ProviderResolution() (handled bool, released bool, settledCost float64) {
	handled, released, _, settledCost = h.Resolution()
	return handled, released, settledCost
}

func (h *StepHold) currentAttemptHandled() (handled bool, settledCost float64, curReserved float64) {
	if h == nil {
		return false, 0, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	curReserved = h.currentReserved
	if curReserved <= 0 {
		curReserved = h.Reserved
	}
	return h.currentHandled, h.settledCost, curReserved
}

// FlatReservation returns the flat peak reservation for kind (0 for local/unknown).
func FlatReservation(kind string) (amount float64, currency string) {
	return reservations[kind], currencies[kind]
}

// ReserveHold commits a peak reservation in budget.db before an external LLM/JEV
// step begins. Its unknown-usage estimate equals the full reservation so crash
// recovery never under-accounts uncommitted external liability.
func (b *Budget) ReserveHold(ctx context.Context, kind, requestHash string, amount float64) (*StepHold, error) {
	if kind == "" || kind == "local" {
		return &StepHold{Kind: kind}, nil
	}
	if b == nil {
		reserved := max(reservations[kind], amount)
		return &StepHold{
			Kind:            kind,
			Reserved:        reserved,
			currentReserved: reserved,
			Currency:        currencies[kind],
		}, nil
	}
	reserved := max(reservations[kind], amount)
	currency := currencies[kind]
	est := Usage{InputTokens: 1}
	switch currency {
	case "CNY":
		est.CNY = reserved
	case "USD":
		est.USD = reserved
	}
	id, err := b.reserveWithin(ctx, kind, requestHash, reserved, 1, est)
	if err != nil {
		return nil, err
	}
	var holdIDs []string
	if id != "" {
		holdIDs = []string{id}
	}
	return &StepHold{
		Kind:            kind,
		HoldID:          id,
		HoldIDs:         holdIDs,
		Reserved:        reserved,
		currentReserved: reserved,
		Currency:        currency,
	}, nil
}

// SettleHold settles a step hold that was not already settled by Provider.
func (b *Budget) SettleHold(ctx context.Context, h *StepHold, usage Usage) (float64, error) {
	if h == nil {
		return 0, nil
	}
	handled, totalCost, curReserved := h.currentAttemptHandled()
	if handled {
		return totalCost, nil
	}
	cost := usage.USD + usage.CNY
	if h.HoldID == "" || b == nil {
		return totalCost + cost, nil
	}
	u := usage
	if u.InputTokens < 1 {
		u.InputTokens = 1
	}
	if u.OutputTokens < 0 {
		u.OutputTokens = 0
	}
	if h.Kind != "openai" && cost > curReserved {
		if h.Currency == "CNY" {
			u.CNY, u.USD = curReserved, 0
		} else {
			u.USD, u.CNY = curReserved, 0
		}
		cost = curReserved
	}
	if err := b.settle(context.WithoutCancel(ctx), h.HoldID, u); err != nil {
		return 0, err
	}
	h.recordSettled(cost)
	_, _, _, totalCost = h.Resolution()
	return totalCost, nil
}

// ReleaseHold releases a step hold ONLY when the call deterministically failed
// before reaching the external model (never on crash or unknown state).
func (b *Budget) ReleaseHold(ctx context.Context, h *StepHold) error {
	if h == nil || h.HoldID == "" || b == nil {
		return nil
	}
	if handled, _, _ := h.currentAttemptHandled(); handled {
		return nil
	}
	if err := b.release(context.WithoutCancel(ctx), h.HoldID); err != nil {
		return err
	}
	h.recordReleased()
	return nil
}
