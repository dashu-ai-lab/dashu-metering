package metering

import (
	"context"
	"errors"
	"testing"
	"time"
)

type receiptLocatorFunc func(context.Context, ReconciliationCandidate) (string, error)

func (f receiptLocatorFunc) FindTaskReceipt(ctx context.Context, c ReconciliationCandidate) (string, error) {
	return f(ctx, c)
}

func TestPostgresReconciliationFindsOnlyAdmittedUnresolvedCalls(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	ra, rb := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	base := pgTaskCommand(t, ctx, a, "reconcile-test")
	base.Request.Bound.Units = 1
	reserve := func(ref string, ttl time.Duration, admit bool) (Reservation, TaskAdmissionCommand) {
		t.Helper()
		c := base
		c.InvocationRef, c.TTL = ref, ttl
		r, err := ra.ReserveTask(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		command := pgAdmission(c, r, ref+"-dispatch", 10)
		if admit {
			grant, err := ra.AdmitTask(ctx, command)
			if err != nil || !grant.First {
				t.Fatal(grant, err)
			}
		}
		return r, command
	}
	_, unknown := reserve("unknown", time.Minute, true)
	if err := ra.MarkUncertain(ctx, base.Principal.Scope, unknown.InvocationRef, unknown.ReservationID, unknown.DispatchRef); err != nil {
		t.Fatal(err)
	}
	expired, stale := reserve("stale", time.Second, true)
	reserve("not-admitted", time.Second, false)
	reserve("still-running", time.Minute, true)
	// Wait for the database's recorded expiry, not an arbitrary fixed delay.
	timer := time.NewTimer(time.Until(expired.ExpiresAt) + 20*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	scope := base.Principal.Scope
	p1, err := rb.ListTaskReconciliations(ctx, scope, 1, nil)
	if err != nil || len(p1.Items) != 1 || p1.Items[0].InvocationRef != unknown.InvocationRef || p1.Next == nil {
		t.Fatal(p1, err)
	}
	if p, err := rb.ListTaskReconciliations(ctx, Scope{scope.Tenant, "wrong-env"}, 1, p1.Next); !errors.Is(err, Invalid) || len(p.Items) != 0 {
		t.Fatal("cursor crossed scopes", p, err)
	}
	p2, err := ra.ListTaskReconciliations(ctx, scope, 1, p1.Next)
	if err != nil || len(p2.Items) != 1 || p2.Items[0].InvocationRef != stale.InvocationRef || p2.Next != nil {
		t.Fatal(p2, err)
	}
	p, err := rb.ListTaskReconciliations(ctx, Scope{"other-tenant", scope.Environment}, 10, nil)
	if err != nil || len(p.Items) != 0 {
		t.Fatal("tenant leak", p, err)
	}
	pgBalances(t, ctx, a, scope.Tenant, 4, 0)
	lookup := receiptLocatorFunc(func(_ context.Context, c ReconciliationCandidate) (string, error) {
		if c.InvocationRef == unknown.InvocationRef {
			return "", DependencyDown
		}
		if c.InvocationRef != stale.InvocationRef || c.DispatchRef != stale.DispatchRef || c.Provider != base.ProviderRef {
			t.Fatal("unexpected provider lookup", c)
		}
		return "verified-stale-evidence", nil
	})
	verify := settlementVerifierFunc(func(_ context.Context, c SettlementEvidence, _ OriginalPricing) (VerifiedConsumption, error) {
		if c.Key != "reconcile-"+stale.ReservationID || c.EvidenceRef != "verified-stale-evidence" {
			t.Fatal(c)
		}
		return VerifiedConsumption{ExternalCallRef: "stale-physical", OccurredAt: time.Now().UTC(), InputTokens: 18}, nil
	})
	price := historicalPricerFunc(func(context.Context, OriginalPricing, VerifiedConsumption) (int64, error) { return 2, nil })
	results, next, err := rb.ReconcileTaskPage(ctx, scope, 10, nil, lookup, verify, price)
	if err != nil || next != nil || len(results) != 2 || !errors.Is(results[0].Err, DependencyDown) || results[1].Err != nil || results[1].State != Settled {
		t.Fatal(results, next, err)
	}
	pgBalances(t, ctx, a, scope.Tenant, 3, 2)
	p, err = ra.ListTaskReconciliations(ctx, scope, 10, nil)
	if err != nil || len(p.Items) != 1 || p.Items[0].InvocationRef != unknown.InvocationRef {
		t.Fatal("unresolved hold lost or settled call still listed", p, err)
	}
}
