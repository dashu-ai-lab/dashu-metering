package metering

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sort"
	"time"
)

type Service struct {
	store         Store
	policy        Policy
	reportAuth    ReportAuthenticator
	proofs        Proofs
	approval      Approval
	now           func() time.Time
	ttl           time.Duration
	taskExecution TaskExecutionResolver
}

func New(store Store, policy Policy, proofs Proofs, approval Approval, ttl time.Duration, clock func() time.Time) (*Service, error) {
	if store == nil || policy == nil || proofs == nil || approval == nil || ttl <= 0 {
		return nil, errors.New("metering requires store, policy, proofs, approval, and positive reservation TTL")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Service{store: store, policy: policy, proofs: proofs, approval: approval, now: clock, ttl: ttl}, nil
}

// NewScopedTaskService opts into strict attribution without changing the HTTP
// contract. The resolver, consistent account metadata and durable Store must be
// supplied at composition time; the local bootstrap remains illustrative.
func NewScopedTaskService(store Store, policy Policy, proofs Proofs, approval Approval, resolver TaskExecutionResolver, ttl time.Duration, clock func() time.Time) (*Service, error) {
	if resolver == nil {
		return nil, errors.New("scoped metering requires verified execution resolution")
	}
	s, err := New(store, policy, proofs, approval, ttl, clock)
	if err != nil {
		return nil, err
	}
	s.taskExecution = resolver
	return s, nil
}
func (s *Service) permit(ctx context.Context, p Principal, a Access, denial Fault) error {
	ok, err := s.policy.Authorize(ctx, p, a)
	if err != nil {
		return classify(err, PolicyDown)
	}
	if !ok {
		return denial
	}
	return nil
}
func (s *Service) readInvocation(ctx context.Context, p Principal, id string) (out Invocation, err error) {
	err = s.store.View(ctx, p.Scope, func(r Reader) error {
		var ok bool
		out, ok = r.Invocation(id)
		if !ok {
			return NotFound
		}
		return nil
	})
	return
}
func keyFor(p Principal, operation, key string) ReceiptKey {
	return ReceiptKey{p.Client, p.Subject, p.Project, operation, key}
}
func replay(tx Reader, key ReceiptKey, fp string) (Receipt, bool, error) {
	old, ok := tx.Receipt(key)
	if ok && old.Fingerprint != fp {
		return Receipt{}, true, ReplayClash
	}
	return old, ok, nil
}
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", Internal
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Service) reserve(ctx context.Context, p Principal, id, key string, in Reserve) (out Reservation, err error) {
	if err = ids(id, in.TaskID, in.ResourceID, in.Bound.Unit, in.Bound.PriceVersion); err != nil {
		return
	}
	if in.Bound.Units <= 0 {
		return out, Invalid
	}
	if in.Project == "" {
		in.Project = p.Project
	} else if !validID(in.Project) {
		return out, Invalid
	} else if p.Project != "" && p.Project != in.Project {
		return out, Forbidden
	}
	a := Access{Action: "metering.reserve", InvocationID: id, TaskID: in.TaskID, ResourceID: in.ResourceID, Project: in.Project}
	if err = s.permit(ctx, p, a, Forbidden); err != nil {
		return
	}
	rk := keyFor(p, "reserve/"+id, key)
	fp := fingerprint(in)
	var replayed bool
	err = s.store.View(ctx, p.Scope, func(r Reader) error { old, ok, e := replay(r, rk, fp); out, replayed = old.Reservation, ok; return e })
	if err != nil || replayed {
		return
	}
	var fence *TaskExecutionFence
	if s.taskExecution != nil {
		f, e := s.taskExecution.ResolveTaskExecution(ctx, p, a)
		if e != nil {
			return out, classify(e, PolicyDown)
		}
		if !f.matches(p, a) {
			return out, Forbidden
		}
		f.Groups = append([]string(nil), f.Groups...)
		fence = &f
	}
	selection, e := s.policy.Accounts(ctx, p, a, in.Bound)
	if e != nil {
		return out, classify(e, PolicyDown)
	}
	accountIDs := append([]string(nil), selection.Other...)
	sort.Strings(accountIDs)
	if selection.Project != "" {
		accountIDs = append([]string{selection.Project}, accountIDs...)
	} else if in.Project != "" {
		return out, PolicyDown
	}
	if len(accountIDs) == 0 {
		return out, PolicyDown
	}
	seen := map[string]bool{}
	for _, accountID := range accountIDs {
		if !validID(accountID) || seen[accountID] {
			return out, PolicyDown
		}
		seen[accountID] = true
	}
	err = s.store.Update(ctx, p.Scope, func(tx Transaction) error {
		if old, ok, e := replay(tx, rk, fp); ok {
			out = old.Reservation
			return e
		}
		if _, ok := tx.Invocation(id); ok {
			return Conflict
		}
		now := s.now().UTC()
		expiry := now.Add(s.ttl)
		accounts := make([]Account, 0, len(accountIDs))
		for _, accountID := range accountIDs {
			account, ok := tx.Account(accountID)
			if !ok || now.Before(account.PeriodStart) || !now.Before(account.PeriodEnd) {
				return DependencyDown
			}
			if fence != nil && (!account.Attribution.matches(*fence) || ((accountID == selection.Project) != (account.Attribution.Kind == "PROJECT"))) {
				return Forbidden
			}
			if account.Unit != in.Bound.Unit || account.PriceVersion != in.Bound.PriceVersion {
				return Conflict
			}
			if account.Limit < 0 || account.Spent < 0 || account.Reserved < 0 {
				return Internal
			}
			if account.Spent > account.Limit || account.Reserved > account.Limit-account.Spent || in.Bound.Units > account.Limit-account.Spent-account.Reserved {
				if accountID == selection.Project {
					return ProjectQuota
				}
				return OtherQuota
			}
			accounts = append(accounts, account)
			if account.PeriodEnd.Before(expiry) {
				expiry = account.PeriodEnd
			}
		}
		rid, e := newID()
		if e != nil {
			return e
		}
		out = Reservation{id, rid, Reserved, accountIDs, in.Bound.Units, expiry}
		for _, account := range accounts {
			account.Reserved += in.Bound.Units
			tx.PutAccount(account)
			tx.Append(LedgerEntry{"RESERVE", id, account.AccountID, in.Bound.Units, 0, now})
		}
		tx.PutInvocation(Invocation{Reservation: out, Request: in, Fence: fence})
		tx.PutReceipt(rk, Receipt{Fingerprint: fp, Reservation: out})
		return nil
	})
	return
}
func (s *Service) invocation(ctx context.Context, p Principal, id string) (Reservation, error) {
	if err := ids(id); err != nil {
		return Reservation{}, err
	}
	i, err := s.readInvocation(ctx, p, id)
	if err != nil {
		return Reservation{}, err
	}
	if err = s.permit(ctx, p, i.access("metering.invocation.read"), NotFound); err != nil {
		return Reservation{}, err
	}
	return i.snapshot(s.now().UTC()), nil
}
func (s *Service) balance(ctx context.Context, p Principal, id string) (out Balance, err error) {
	if err = ids(id); err != nil {
		return
	}
	if err = s.permit(ctx, p, Access{Action: "metering.balance.read", AccountID: id}, NotFound); err != nil {
		return
	}
	err = s.store.View(ctx, p.Scope, func(r Reader) error {
		a, ok := r.Account(id)
		if !ok {
			return NotFound
		}
		out = a.Balance
		return nil
	})
	return
}

func (s *Service) settle(ctx context.Context, p Principal, id, key string, in Settlement) (Reservation, error) {
	if err := ids(id, in.ReceiptRef, in.Unit); err != nil {
		return Reservation{}, err
	}
	if in.OccurredAt.IsZero() {
		return Reservation{}, Missing
	}
	if in.ActualUnits < 0 {
		return Reservation{}, Invalid
	}
	in.OccurredAt = in.OccurredAt.UTC()
	return s.finalize(ctx, p, id, key, &in, "")
}
func (s *Service) release(ctx context.Context, p Principal, id, key, evidence string) (Reservation, error) {
	if err := ids(id, evidence); err != nil {
		return Reservation{}, err
	}
	return s.finalize(ctx, p, id, key, nil, evidence)
}
func settledWith(a, b *Settlement) bool {
	return a != nil && b != nil && a.ReceiptRef == b.ReceiptRef && a.ActualUnits == b.ActualUnits && a.Unit == b.Unit && a.OccurredAt.Equal(b.OccurredAt)
}
func finalState(i Invocation, in *Settlement, evidence string) (bool, error) {
	switch i.State {
	case Settled:
		if settledWith(i.Settlement, in) {
			return true, nil
		}
		return true, Conflict
	case Released:
		if in == nil && i.EvidenceRef == evidence {
			return true, nil
		}
		return true, Conflict
	case Reserved, Reconciling:
		if in != nil && i.Request.Bound.Unit != in.Unit {
			return true, Conflict
		}
		return false, nil
	default:
		return true, Internal
	}
}
func (s *Service) finalize(ctx context.Context, p Principal, id, key string, in *Settlement, evidence string) (out Reservation, err error) {
	i, e := s.readInvocation(ctx, p, id)
	if e != nil {
		return out, e
	}
	action := "metering.release"
	fp := fingerprint(evidence)
	if in != nil {
		action = "metering.settle"
		fp = fingerprint(in)
	}
	if err = s.permit(ctx, p, i.access(action), Forbidden); err != nil {
		return
	}
	rk := keyFor(p, action+"/"+id, key)
	var replayed bool
	err = s.store.View(ctx, p.Scope, func(r Reader) error { old, ok, e := replay(r, rk, fp); out, replayed = old.Reservation, ok; return e })
	if err != nil || replayed {
		return
	}
	// Verify evidence outside the storage transaction; authoritative references
	// are immutable. The current state is checked again before applying changes.
	if done, e := finalState(i, in, evidence); !done {
		if in != nil {
			e = s.proofs.ConfirmUsage(ctx, p, i, *in)
		} else {
			e = s.proofs.ConfirmZero(ctx, p, i, evidence)
		}
		if e != nil {
			return out, classify(e, DependencyDown)
		}
	} else if e != nil {
		return out, e
	}
	err = s.store.Update(ctx, p.Scope, func(tx Transaction) error {
		if old, ok, e := replay(tx, rk, fp); ok {
			out = old.Reservation
			return e
		}
		i, ok := tx.Invocation(id)
		if !ok {
			return NotFound
		}
		if done, e := finalState(i, in, evidence); done {
			if e != nil {
				return e
			}
			out = i.snapshot(s.now().UTC())
			tx.PutReceipt(rk, Receipt{Fingerprint: fp, Reservation: out})
			return nil
		}
		now := s.now().UTC()
		actual := int64(0)
		ref := evidence
		if in != nil {
			i.State = Settled
			i.Settlement = in
			actual = in.ActualUnits
			ref = in.ReceiptRef
		} else {
			i.State = Released
			i.EvidenceRef = evidence
		}
		for _, accountID := range i.AccountRefs {
			a, ok := tx.Account(accountID)
			if !ok {
				return DependencyDown
			}
			if a.Reserved < i.ReservedUnits || a.Spent < 0 || actual > math.MaxInt64-a.Spent {
				return Internal
			}
			a.Reserved -= i.ReservedUnits
			a.Spent += actual
			tx.PutAccount(a)
			tx.Append(LedgerEntry{string(i.State), ref, a.AccountID, -i.ReservedUnits, actual, now})
		}
		tx.PutInvocation(i)
		out = i.snapshot(now)
		tx.PutReceipt(rk, Receipt{Fingerprint: fp, Reservation: out})
		return nil
	})
	return
}

func (s *Service) change(ctx context.Context, p Principal, key string, in QuotaChange) (out LimitReceipt, err error) {
	if err = ids(in.AccountID, in.ApprovalID, in.ExpectedRevision); err != nil {
		return
	}
	if in.InputDigest == "" {
		return out, Missing
	}
	if in.NewLimit < 0 || !isDigest(in.InputDigest) {
		return out, Invalid
	}
	if err = s.permit(ctx, p, Access{Action: "metering.quota.change", AccountID: in.AccountID}, Forbidden); err != nil {
		return
	}
	rk := keyFor(p, "quota.change", key)
	fp := fingerprint(in)
	op := fingerprint(struct {
		Scope       Scope
		Key         ReceiptKey
		Fingerprint string
	}{p.Scope, rk, fp})
	err = s.store.Update(ctx, p.Scope, func(tx Transaction) error {
		if old, ok, e := replay(tx, rk, fp); ok {
			out = old.Limit
			return e
		}
		if in.InputDigest != QuotaDigest(in) {
			return Conflict
		}
		a, ok := tx.Account(in.AccountID)
		if !ok {
			return NotFound
		}
		if a.Revision != in.ExpectedRevision {
			return Conflict
		}
		revision, e := newID()
		if e != nil {
			return e
		}
		// Serialize the revision precondition and application. If approval consumption
		// returns unknown, no local write occurs; the same input/key retries the same
		// approval operation. A production Store needs durable recovery for this boundary.
		if e = s.approval.ConsumeQuotaChange(ctx, p, op, in); e != nil {
			return classify(e, DependencyDown)
		}
		a.Revision = revision
		a.Limit = in.NewLimit
		tx.PutAccount(a)
		tx.Append(LedgerEntry{"QUOTA_CHANGE", op, a.AccountID, 0, 0, s.now().UTC()})
		out = LimitReceipt{a.AccountID, a.Limit, a.Revision}
		tx.PutReceipt(rk, Receipt{Fingerprint: fp, Limit: out})
		return nil
	})
	return
}
