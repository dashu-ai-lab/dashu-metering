package metering

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SettlementEvidence names a receipt; it does not assert usage, charge, or fee version.
type SettlementEvidence struct {
	Scope
	InvocationRef, ReservationID, DispatchRef, Key, EvidenceRef string
}

// OriginalPricing is read from the persisted invocation, never from the receipt.
type OriginalPricing struct {
	Scope
	Provider, Resource, ResourceVersion, ResourceDigest string
	Binding, LogicalModel, Tool, Unit, Version          string
	Generation                                          int64
	ReservedAt                                          time.Time
}

type VerifiedConsumption struct {
	ExternalCallRef           string
	OccurredAt                time.Time
	InputTokens, OutputTokens int64
	ToolCalls                 int64
	ZeroUse                   bool

	// 可选分项必须来自已验证的上游回执；缺失值不能通过其他计数推断。
	TotalTokens, CachedInputTokens, ReasoningTokens *int64
	LatencyMS                                       *int64
	ResultStatus                                    string
}

// TaskUsageVerifier verifies terminal provider evidence for exactly the
// admitted physical dispatch and returns immutable, normalized measurements.
// A timeout, in-flight call or missing receipt must be an error, not ZeroUse.
type TaskUsageVerifier interface {
	VerifyTaskUsage(context.Context, SettlementEvidence, OriginalPricing) (VerifiedConsumption, error)
}

type HistoricalTaskPricer interface {
	PriceVerifiedTaskUsage(context.Context, OriginalPricing, VerifiedConsumption) (int64, error)
}

// GetTaskSettlement reads a committed result for an already authorized caller.
// NotFound is not proof of zero usage and never releases the original hold.
func (s PostgresReservations) GetTaskSettlement(ctx context.Context, cmd SettlementEvidence) (State, error) {
	_, prior, err := s.prepareTaskSettlement(ctx, cmd)
	if err != nil {
		return "", err
	}
	if prior == "" {
		return "", NotFound
	}
	return prior, nil
}

// ResolveTaskUsage is the evidence-driven task settlement entry point for an
// already authorized caller. A historical rate prices actual consumption, even
// if it exceeds the original hold. Committed replay needs no external reads.
func (s PostgresReservations) ResolveTaskUsage(ctx context.Context, cmd SettlementEvidence, verifier TaskUsageVerifier, pricer HistoricalTaskPricer) (State, error) {
	original, prior, err := s.prepareTaskSettlement(ctx, cmd)
	if err != nil || prior != "" {
		return prior, err
	}
	if verifier == nil {
		return "", DependencyDown
	}
	usage, err := verifier.VerifyTaskUsage(ctx, cmd, original)
	if err != nil {
		return "", classify(err, DependencyDown)
	}
	if !validID(usage.ExternalCallRef) || usage.OccurredAt.IsZero() || usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.ToolCalls < 0 {
		return "", Conflict
	}
	proof := VerifiedUsage
	var units int64
	if usage.ZeroUse {
		if usage.InputTokens != 0 || usage.OutputTokens != 0 || usage.ToolCalls != 0 {
			return "", Conflict
		}
		proof = VerifiedZero
	} else {
		if (original.LogicalModel != "" && (usage.ToolCalls != 0 || usage.InputTokens == 0 && usage.OutputTokens == 0)) ||
			(original.Tool != "" && (usage.ToolCalls != 1 || usage.InputTokens != 0 || usage.OutputTokens != 0)) {
			return "", Conflict
		}
		if pricer == nil {
			return "", DependencyDown
		}
		units, err = pricer.PriceVerifiedTaskUsage(ctx, original, usage)
		if err != nil {
			return "", classify(err, DependencyDown)
		}
		if units < 0 {
			return "", Conflict
		}
	}
	// 分项与结算同事务提交，避免账本已扣费而查询侧丢失可信 Token 事实。
	measurement, err := measurementFromVerified(original, usage)
	if err != nil {
		return "", err
	}
	return s.Resolve(ctx, TerminalCommand{Scope: cmd.Scope, InvocationRef: cmd.InvocationRef,
		ReservationID: cmd.ReservationID, Key: cmd.Key, ProviderRef: original.Provider,
		DispatchRef: cmd.DispatchRef, ExternalCallRef: usage.ExternalCallRef, EvidenceRef: cmd.EvidenceRef,
		Kind: proof, ActualUnits: units, Unit: original.Unit, PriceVersion: original.Version,
		OccurredAt: usage.OccurredAt, Measurement: measurement})
}

func (s PostgresReservations) prepareTaskSettlement(ctx context.Context, cmd SettlementEvidence) (o OriginalPricing, prior State, err error) {
	if err = ids(cmd.Key, cmd.DispatchRef, cmd.EvidenceRef); err != nil {
		return o, "", err
	}
	// Release the lock before provider/price calls. Resolve rechecks the immutable
	// dispatch identity in its write transaction and serializes concurrent commits.
	tx, v, err := s.beginInvocation(ctx, cmd.Scope, cmd.InvocationRef, cmd.ReservationID)
	if err != nil {
		return o, "", err
	}
	defer tx.Rollback()
	o.Scope, o.Provider = cmd.Scope, v.provider
	var key, disposition, evidence, external sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT i.resource_ref,i.version_ref,i.created_at,f.resource_digest,f.binding_id,f.binding_generation,
 coalesce(f.logical_model_ref,''),coalesce(f.tool_key,''),f.unit,f.price_version,
 r.command_key,r.disposition,i.evidence_ref,i.external_call_id
 FROM meter.invocation_scope f JOIN meter.invocations i ON (i.tenant_id,i.id)=(f.tenant_id,f.invocation_id)
 JOIN meter.invocation_admissions a ON (a.tenant_id,a.invocation_id)=(f.tenant_id,f.invocation_id)
 LEFT JOIN meter.invocation_resolution r ON (r.tenant_id,r.invocation_id)=(f.tenant_id,f.invocation_id)
 WHERE f.tenant_id=$1 AND f.invocation_id=$2::uuid AND a.dispatch_ref=$3 AND f.context_kind='TASK'`, cmd.Tenant, v.id, cmd.DispatchRef).
		Scan(&o.Resource, &o.ResourceVersion, &o.ReservedAt, &o.ResourceDigest, &o.Binding, &o.Generation, &o.LogicalModel, &o.Tool, &o.Unit, &o.Version,
			&key, &disposition, &evidence, &external)
	if errors.Is(err, sql.ErrNoRows) {
		return o, "", Conflict
	}
	if err != nil {
		return o, "", err
	}
	state := State(v.state)
	switch state {
	case Settled, Released:
		if !key.Valid || !disposition.Valid || State(disposition.String) != state || !evidence.Valid || !validID(external.String) {
			return o, "", Internal
		}
		if key.String != cmd.Key {
			return o, "", Conflict
		}
		if evidence.String != cmd.EvidenceRef {
			return o, "", ReplayClash
		}
		return o, state, nil
	case State("PENDING"), State("UNKNOWN"):
		if key.Valid || disposition.Valid || evidence.Valid || external.Valid {
			return o, "", Internal
		}
		return o, "", nil
	default:
		return o, "", Internal
	}
}
