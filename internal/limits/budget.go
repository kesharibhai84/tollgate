package limits

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/kesharibhai84/tollgate/internal/config"
	"github.com/kesharibhai84/tollgate/internal/policy"
)

var (
	// ErrBudgetExceeded: the reservation doesn't fit in what is left this month.
	ErrBudgetExceeded = errors.New("monthly budget exceeded")
	// ErrBudgetUnavailable: Redis is down, so spend can't be checked; budgets
	// fail closed (ADR-0007).
	ErrBudgetUnavailable = errors.New("budget can't be checked right now")
)

// keyTTL keeps a month's budget keys for 40 days after their last write.
const keyTTL = 40 * 24 * time.Hour

// reconcileTimeout is longer than the request-path timeout: reconciling
// happens after the answer was sent, so it costs the client nothing, and
// losing it would leave spend unrecorded.
const reconcileTimeout = time.Second

// Budgets checks and records monthly spend.
type Budgets struct {
	redis *Redis
	ttl   time.Duration // reservation lifetime (decision 30)
	m     *Metrics
}

func NewBudgets(r *Redis, reservationTTL time.Duration, m *Metrics) *Budgets {
	return &Budgets{redis: r, ttl: reservationTTL, m: m}
}

// Reservation is budget held for one request until it is reconciled.
type Reservation struct {
	keys   []string
	id     string
	Amount config.MicroUSD
}

func monthKeys(tenant string, now time.Time) []string {
	base := fmt.Sprintf("budget:{%s}:%s", tenant, now.UTC().Format("200601"))
	return []string{base, base + ":res", base + ":amt"}
}

// Reserve holds amount of the tenant's budget for the month containing now
// (the gateway's UTC clock names the month, decision 28).
func (b *Budgets) Reserve(ctx context.Context, tenant string, budget policy.Budget, amount config.MicroUSD, now time.Time) (*Reservation, error) {
	var idb [12]byte
	_, _ = rand.Read(idb[:])
	r := &Reservation{keys: monthKeys(tenant, now), id: hex.EncodeToString(idb[:]), Amount: amount}
	res, err := b.redis.run(ctx, b.redis.timeout, reserveScript, r.keys,
		r.id, int64(amount), int64(budget.MonthlyUSD), b.ttl.Milliseconds(), int64(keyTTL.Seconds()))
	if err != nil {
		b.m.reject("budget_unavailable")
		return nil, fmt.Errorf("%w: %w", ErrBudgetUnavailable, err)
	}
	v, ok := res.([]any)
	if !ok || len(v) != 3 {
		return nil, fmt.Errorf("%w: unexpected reply %v", ErrBudgetUnavailable, res)
	}
	if okv, _ := v[0].(int64); okv != 1 {
		b.m.reject("budget_exceeded")
		return nil, ErrBudgetExceeded
	}
	return r, nil
}

// Reconcile replaces the reservation with the actual cost. If Redis can't
// be reached, the reservation expires after its lifetime instead, and the
// spend is lost: counted in tollgate_budget_reconcile_failed_total.
func (b *Budgets) Reconcile(ctx context.Context, r *Reservation, actual config.MicroUSD) error {
	_, err := b.redis.run(context.WithoutCancel(ctx), reconcileTimeout, reconcileScript, r.keys,
		r.id, int64(actual), int64(keyTTL.Seconds()))
	if err != nil {
		b.m.reconcileFail()
	}
	return err
}

// Spend returns the tenant's recorded spend and reserved amount for the
// month containing now.
func (b *Budgets) Spend(ctx context.Context, tenant string, now time.Time) (spent, reserved config.MicroUSD, err error) {
	vals, err := b.redis.c.HMGet(ctx, monthKeys(tenant, now)[0], "spent", "reserved").Result()
	if err != nil {
		return 0, 0, err
	}
	parse := func(v any) config.MicroUSD {
		s, _ := v.(string)
		var n int64
		_, _ = fmt.Sscan(s, &n)
		return config.MicroUSD(n)
	}
	return parse(vals[0]), parse(vals[1]), nil
}
