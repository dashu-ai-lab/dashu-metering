package metering

import (
	"context"
	"sync"
)

// Transactions are scoped to a verified tenant/environment. Update must commit
// invocation, account, ledger, and idempotency changes together or none at all.
// Return DatabaseDown only for a confirmed storage outage. Store implementations
// must not automatically rerun a callback that has external side effects.
type Store interface {
	View(context.Context, Scope, func(Reader) error) error
	Update(context.Context, Scope, func(Transaction) error) error
}
type ReceiptKey struct{ Client, Subject, Project, Operation, Key string }
type Receipt struct {
	Fingerprint string
	Reservation Reservation
	Limit       LimitReceipt
}
type Reader interface {
	Account(string) (Account, bool)
	Invocation(string) (Invocation, bool)
	Receipt(ReceiptKey) (Receipt, bool)
}
type Transaction interface {
	Reader
	PutAccount(Account)
	PutInvocation(Invocation)
	PutReceipt(ReceiptKey, Receipt)
	Append(LedgerEntry)
}

type partition struct {
	accounts    map[string]Account
	invocations map[string]Invocation
	receipts    map[ReceiptKey]Receipt
	ledger      []LedgerEntry
}

func (p *partition) Account(k string) (Account, bool) { v, ok := p.accounts[k]; return v, ok }
func cloneReservation(v Reservation) Reservation {
	v.AccountRefs = append([]string(nil), v.AccountRefs...)
	return v
}
func cloneInvocation(v Invocation) Invocation {
	v.Reservation = cloneReservation(v.Reservation)
	if v.Fence != nil {
		f := *v.Fence
		f.Groups = append([]string(nil), f.Groups...)
		v.Fence = &f
	}
	if v.Settlement != nil {
		s := *v.Settlement
		v.Settlement = &s
	}
	return v
}
func (p *partition) Invocation(k string) (Invocation, bool) {
	v, ok := p.invocations[k]
	return cloneInvocation(v), ok
}
func (p *partition) Receipt(k ReceiptKey) (Receipt, bool) {
	v, ok := p.receipts[k]
	v.Reservation = cloneReservation(v.Reservation)
	return v, ok
}

type delta struct {
	partition
	base *partition
}

func (d *delta) Account(k string) (Account, bool) {
	if v, ok := d.partition.Account(k); ok {
		return v, true
	}
	return d.base.Account(k)
}
func (d *delta) Invocation(k string) (Invocation, bool) {
	if v, ok := d.partition.Invocation(k); ok {
		return v, true
	}
	return d.base.Invocation(k)
}
func (d *delta) Receipt(k ReceiptKey) (Receipt, bool) {
	if v, ok := d.partition.Receipt(k); ok {
		return v, true
	}
	return d.base.Receipt(k)
}
func (d *delta) PutAccount(v Account)       { d.accounts[v.AccountID] = v }
func (d *delta) PutInvocation(v Invocation) { d.invocations[v.InvocationID] = cloneInvocation(v) }
func (d *delta) PutReceipt(k ReceiptKey, v Receipt) {
	v.Reservation = cloneReservation(v.Reservation)
	d.receipts[k] = v
}
func (d *delta) Append(e LedgerEntry) { d.ledger = append(d.ledger, e) }
func newPartition() partition {
	return partition{accounts: map[string]Account{}, invocations: map[string]Invocation{}, receipts: map[ReceiptKey]Receipt{}}
}

// MemoryStore 只供本地测试夹具使用；cmd/metering 组合根不装配它，生产必须用两库事务仓储。
// MemoryStore is for local integration and tests. A deployed service must
// supply a durable Store; restarting this adapter loses balances and receipts.
type MemoryStore struct {
	mu         sync.RWMutex
	partitions map[Scope]*partition
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{partitions: make(map[Scope]*partition)} }
func (s *MemoryStore) View(ctx context.Context, scope Scope, fn func(Reader) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if ctx.Err() != nil {
		return Internal
	}
	p := s.partitions[scope]
	if p == nil {
		p = &partition{}
	}
	return fn(p)
}
func (s *MemoryStore) Update(ctx context.Context, scope Scope, fn func(Transaction) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return Internal
	}
	p := s.partitions[scope]
	if p == nil {
		fresh := newPartition()
		p = &fresh
	}
	d := &delta{partition: newPartition(), base: p}
	if err := fn(d); err != nil {
		return err
	}
	for k, v := range d.accounts {
		p.accounts[k] = v
	}
	for k, v := range d.invocations {
		p.invocations[k] = v
	}
	for k, v := range d.receipts {
		p.receipts[k] = v
	}
	p.ledger = append(p.ledger, d.ledger...)
	s.partitions[scope] = p
	return nil
}
