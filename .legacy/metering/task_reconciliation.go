package metering

import (
	"context"
	"database/sql"
	"time"
)

// ReconciliationCandidate contains only the identifiers for looking up a
// previously admitted physical request. It grants no permission to send again.
type ReconciliationCandidate struct {
	Scope
	InvocationRef, ReservationID, DispatchRef, Provider string
	AdmittedAt                                          time.Time
}

// ReconciliationCursor is in-process only and bound to one authorized scope.
// If exposed by a future API, it must first be wrapped in an authenticated token.
type ReconciliationCursor struct {
	scope       Scope
	asOf, after time.Time
	id          string
}

type ReconciliationPage struct {
	Items []ReconciliationCandidate
	Next  *ReconciliationCursor
}

// ListTaskReconciliations reads admitted UNKNOWN calls and admitted PENDING
// calls whose reservation timed out. It does not lock calls, modify the ledger,
// or infer that an expired reservation means no usage. Caller must enforce
// the reconciliation service identity and allowed tenant/environment first.
func (s PostgresReservations) ListTaskReconciliations(ctx context.Context, scope Scope, limit int, cursor *ReconciliationCursor) (ReconciliationPage, error) {
	if err := ids(scope.Tenant, scope.Environment); err != nil {
		return ReconciliationPage{}, err
	}
	if limit < 1 || limit > 100 || (cursor != nil && (cursor.scope != scope || cursor.asOf.IsZero() || cursor.after.IsZero() || cursor.after.After(cursor.asOf) || !canonicalAccountID(cursor.id))) {
		return ReconciliationPage{}, Invalid
	}
	if s.DB == nil {
		return ReconciliationPage{}, DatabaseDown
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReconciliationPage{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, scope.Tenant); err != nil {
		return ReconciliationPage{}, err
	}
	var asOf time.Time
	var after, id any
	if cursor == nil {
		if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&asOf); err != nil {
			return ReconciliationPage{}, err
		}
	} else {
		asOf, after, id = cursor.asOf, cursor.after, cursor.id
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.invocation_ref,i.id::text,a.dispatch_ref,i.provider_ref,a.admitted_at
 FROM meter.invocations i
 JOIN meter.invocation_scope f ON (f.tenant_id,f.invocation_id)=(i.tenant_id,i.id)
 JOIN meter.reservation_commands r ON (r.tenant_id,r.invocation_id)=(i.tenant_id,i.id)
 JOIN meter.invocation_admissions a ON (a.tenant_id,a.invocation_id)=(i.tenant_id,i.id)
 WHERE i.tenant_id=$1 AND i.environment_ref=$2 AND r.environment_ref=$2 AND f.context_kind='TASK'
 AND a.admitted_at<=$3 AND (i.status='UNKNOWN' OR (i.status='PENDING' AND i.reservation_expires_at<=$3))
 AND ($4::timestamptz IS NULL OR (a.admitted_at,i.id)>($4::timestamptz,$5::uuid))
 ORDER BY a.admitted_at,i.id LIMIT $6`, scope.Tenant, scope.Environment, asOf, after, id, limit+1)
	if err != nil {
		return ReconciliationPage{}, err
	}
	defer rows.Close()
	page := ReconciliationPage{Items: make([]ReconciliationCandidate, 0, limit+1)}
	for rows.Next() {
		item := ReconciliationCandidate{Scope: scope}
		if err = rows.Scan(&item.InvocationRef, &item.ReservationID, &item.DispatchRef, &item.Provider, &item.AdmittedAt); err != nil {
			return ReconciliationPage{}, err
		}
		page.Items = append(page.Items, item)
	}
	if err = rows.Err(); err != nil {
		return ReconciliationPage{}, err
	}
	if len(page.Items) > limit {
		last := page.Items[limit-1]
		page.Items = page.Items[:limit]
		page.Next = &ReconciliationCursor{scope, asOf, last.AdmittedAt, last.ReservationID}
	}
	if err = tx.Commit(); err != nil {
		return ReconciliationPage{}, err
	}
	return page, nil
}

// TaskReceiptLocator finds an immutable evidence reference for the exact
// recorded dispatch, using a read-only provider query. Pending, missing and
// ambiguous evidence are errors; this interface cannot submit a new dispatch.
type TaskReceiptLocator interface {
	FindTaskReceipt(context.Context, ReconciliationCandidate) (string, error)
}

type ReconciliationResult struct {
	Candidate ReconciliationCandidate
	State     State
	Err       error
}

// ReconcileTaskPage executes one bounded page of recovery. A durable command
// key is derived from the original reservation, never from a retry number.
// Failed items retain their holds and are eligible on the next scan from the
// beginning. No goroutine, schedule, or network implementation is implicit.
func (s PostgresReservations) ReconcileTaskPage(ctx context.Context, scope Scope, limit int, cursor *ReconciliationCursor, locator TaskReceiptLocator, verifier TaskUsageVerifier, pricer HistoricalTaskPricer) ([]ReconciliationResult, *ReconciliationCursor, error) {
	if locator == nil || verifier == nil || pricer == nil {
		return nil, nil, DependencyDown
	}
	page, err := s.ListTaskReconciliations(ctx, scope, limit, cursor)
	if err != nil {
		return nil, nil, err
	}
	results := make([]ReconciliationResult, 0, len(page.Items))
	for _, item := range page.Items {
		if err := ctx.Err(); err != nil {
			return results, nil, err // do not advance past unprocessed entries
		}
		r := ReconciliationResult{Candidate: item}
		evidence, err := locator.FindTaskReceipt(ctx, item)
		if err != nil {
			r.Err = classify(err, DependencyDown)
		} else if !validID(evidence) {
			r.Err = DependencyDown
		} else {
			cmd := SettlementEvidence{Scope: scope, InvocationRef: item.InvocationRef, ReservationID: item.ReservationID, DispatchRef: item.DispatchRef,
				Key: "reconcile-" + item.ReservationID, EvidenceRef: evidence}
			r.State, r.Err = s.ResolveTaskUsage(ctx, cmd, verifier, pricer)
		}
		results = append(results, r)
	}
	if err := ctx.Err(); err != nil {
		return results, nil, err
	}
	return results, page.Next, nil
}
