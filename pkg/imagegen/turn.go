package imagegen

import (
	"context"
	"sync/atomic"
)

type turnBudgetKey struct{}

// turnBudget counts the images reserved within a single agent turn. A pointer to
// it is stored in the context so the tool-dispatch goroutines of one parallel
// tool-call batch share a single atomic counter — the per-turn cap therefore
// holds even when the model emits several generate_image calls at once.
type turnBudget struct{ used atomic.Int64 }

// WithTurnBudget starts a fresh per-turn image budget.
func WithTurnBudget(ctx context.Context) context.Context {
	return WithTurnBudgetUsed(ctx, 0)
}

// WithTurnBudgetUsed restores reservations made before a turn paused.
func WithTurnBudgetUsed(ctx context.Context, used int64) context.Context {
	b := &turnBudget{}
	if used > 0 {
		b.used.Store(used)
	}
	return context.WithValue(ctx, turnBudgetKey{}, b)
}

// TurnBudgetUsed returns the current reservation count, or zero outside a turn.
func TurnBudgetUsed(ctx context.Context) int64 {
	if b, ok := ctx.Value(turnBudgetKey{}).(*turnBudget); ok {
		return b.used.Load()
	}
	return 0
}

// ReserveTurnSlot atomically claims one image slot for the current turn and
// reports whether the reservation is within maxPerTurn. It returns true
// (allowed) when no budget is attached to ctx or when maxPerTurn <= 0 (cap
// disabled); otherwise it increments the shared counter and returns false once
// the count would exceed maxPerTurn. Because the increment happens even for a
// denied call, a turn that hits the cap stays capped for every subsequent call
// — the comparison is monotonic.
func ReserveTurnSlot(ctx context.Context, maxPerTurn int) bool {
	b, ok := ctx.Value(turnBudgetKey{}).(*turnBudget)
	if !ok || maxPerTurn <= 0 {
		return true
	}
	return b.used.Add(1) <= int64(maxPerTurn)
}
