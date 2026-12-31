package meterstore

import (
	"context"
	"database/sql"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 恢复扫描与退避只读写 meter 单库；外部证据验真始终在事务外完成。
const (
	postponeCheck = `UPDATE meter.invocations SET reservation_state='RECONCILING',
	    next_check_at=$4::timestamptz
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3
	      AND reservation_state IN ('RESERVED','RECONCILING')
	      AND (next_check_at IS NULL OR next_check_at <= $5::timestamptz)`

	readDueInvocations = `SELECT invocation_id::text FROM meter.invocations
	    WHERE environment_ref=$1 AND tenant_id=$2
	      AND reservation_state IN ('RESERVED','RECONCILING')
	      AND next_check_at IS NOT NULL AND next_check_at <= $3::timestamptz
	    ORDER BY next_check_at, invocation_id LIMIT $4`

	recoveryScanLimit = 200
)

// MeterRecoveryScanner 只读列出到点未决调用，避免重启后另建物理调用或补发许可。
type MeterRecoveryScanner struct{ db *sql.DB }

func NewRecoveryScanner(db *sql.DB) (*MeterRecoveryScanner, error) {
	if db == nil {
		return nil, specconst.Fail(specconst.CodeMisconfigured, "恢复扫描端口未装配", nil)
	}
	return &MeterRecoveryScanner{db: db}, nil
}

// Due 按权威读取时点给出稳定调用标识，不返回账本或供应商正文。
func (s *MeterRecoveryScanner) Due(ctx context.Context, scope application.Scope,
	now string) ([]string, error) {
	if s == nil || s.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return nil, specconst.Fail(specconst.CodeBadValue, "缺少可信作用域", nil)
	}
	rows, err := s.db.QueryContext(ctx, readDueInvocations, scope.Environment,
		scope.Tenant, now, recoveryScanLimit)
	if err != nil {
		return nil, infraError(err)
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, infraError(err)
		}
		out = append(out, id)
	}
	return out, infraError(rows.Err())
}

// Postpone 在事务内二次查状态后只写 RECONCILING 与下次查证时点，保留全额占额。
func (a *admissionTx) Postpone(ctx context.Context, invocation, now, next string) error {
	state, err := a.finalState(ctx, invocation)
	if err != nil {
		return err
	}
	if terminal(state.State) {
		return application.ErrAdmissionConflict
	}
	return a.execOne(ctx, postponeCheck, a.tx.scope.Environment, a.tx.scope.Tenant,
		invocation, next, now)
}
