package transaction

import (
	"context"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

type ExecutionRequest struct {
	To       common.Address
	Data     []byte
	Deadline time.Time
}

// ExecutionTicket owns one submission and its canonical receipt. Signed remains
// true after polling so callers can distinguish unsigned failures from lost evidence.
type ExecutionTicket interface {
	Busy() bool
	Signed() bool
	Poll(context.Context) (*ExecutionResult, error)
}

type ExecutionGroupSender interface {
	SubmitGroup(context.Context, []ExecutionRequest) ([]ExecutionTicket, error)
}

type executionTicket struct {
	*Sender
	signed bool
}

func (t executionTicket) Signed() bool { return t.signed }

// MaxExecutionGroup bounds consecutive nonces admitted together.
const MaxExecutionGroup = maxSameBlockTransactions

// SubmitGroup sends independently validated execution envelopes together.
// The caller's context bounds signing. Each returned ticket tracks its own
// receipt past the request's deadline, just as the single strict sender does.
func (s *Sender) SubmitGroup(ctx context.Context, requests []ExecutionRequest) ([]ExecutionTicket, error) {
	if s.manager == nil {
		return nil, errors.New("transaction manager required")
	}
	if s.Busy() {
		return nil, ErrBusy
	}
	if len(requests) == 0 || len(requests) > MaxExecutionGroup {
		return nil, errors.New("invalid execution group size")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	works, err := s.manager.sendPreparedGroup(ctx, true, func(ctx context.Context) ([]Request, time.Time, error) {
		cutoff, _ := ctx.Deadline()
		target := BundleTarget{}
		if s.manager.cfg.BundleRouter == nil && (s.manager.cfg.BroadcastBundle != nil || s.manager.cfg.BroadcastBundleGroup != nil) {
			head, err := s.manager.backend.HeaderByNumber(ctx, nil)
			if err != nil {
				return nil, time.Time{}, err
			}
			if head == nil || head.Number == nil || !head.Number.IsUint64() || head.Number.Uint64()+1 == 0 {
				return nil, time.Time{}, errors.New("invalid bundle target head")
			}
			target = BundleTarget{BlockNumber: head.Number.Uint64() + 1, Latest: cutoff}
		}
		txs := make([]Request, len(requests))
		for i, req := range requests {
			txs[i] = Request{
				To: req.To, Data: req.Data, Deadline: req.Deadline, Label: "execute_recipe", Solver: s.name,
				OptimizeAccessList: true, Bundle: target,
			}
		}
		return txs, cutoff, nil
	})
	if err != nil {
		return nil, err
	}
	tickets := make([]ExecutionTicket, len(works))
	for i, w := range works {
		<-w.ready
		tickets[i] = executionTicket{Sender: &Sender{manager: s.manager, name: s.name, active: w}, signed: w.signed}
	}
	return tickets, nil
}

type ExecutionResult struct {
	Hash      common.Hash
	Execution *provider.Execution
	Reverted  bool
}

// Sender retains the keeper's request ticket; signing and observation belong to Manager.
type Sender struct {
	Deadline func() time.Time
	mu       sync.Mutex
	manager  *Manager
	name     string
	active   *work
}

func (m *Manager) Sender(name string) *Sender { return &Sender{manager: m, name: name} }
func (s *Sender) Busy() bool                  { s.mu.Lock(); defer s.mu.Unlock(); return s.active != nil }
func (s *Sender) Submit(ctx context.Context, req ExecutionRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return ErrBusy
	}
	if s.manager == nil {
		return errors.New("transaction manager required")
	}
	request := Request{To: req.To, Data: req.Data, Deadline: req.Deadline, Label: "execute_recipe", Solver: s.name, OptimizeAccessList: true}
	if request.Deadline.IsZero() && s.Deadline != nil {
		request.Deadline = s.Deadline()
	}
	w, accepted := s.manager.admit(ctx, request, true)
	if !accepted {
		return ctx.Err()
	}
	s.active = w
	<-w.ready
	if !w.signed {
		result := <-w.results
		s.active = nil
		return result.Err
	}
	return ctx.Err()
}
func (s *Sender) Poll(ctx context.Context) (*ExecutionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case result := <-s.active.results:
		if result.Uncertain() && !errors.Is(result.Err, ErrNonceConsumed) {
			s.active.results <- result
			return nil, result.Err
		}
		s.active = nil
		if result.Err != nil {
			return nil, result.Err
		}
		execution, err := executionFromReceipt(result.Receipt, result.Hash)
		if err != nil {
			return nil, err
		}
		return &ExecutionResult{Hash: result.Hash, Execution: execution, Reverted: result.Reverted()}, nil
	default:
	}
	select {
	case err := <-s.active.errors:
		return nil, err
	default:
		return nil, nil
	}
}

func executionFromReceipt(receipt *types.Receipt, hash common.Hash) (*provider.Execution, error) {
	if receipt == nil || receipt.TxHash != hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || receipt.BlockHash == (common.Hash{}) || receipt.Status > 1 {
		return nil, errors.New("invalid transaction receipt")
	}
	execution := &provider.Execution{TxHash: receipt.TxHash, BlockNumber: receipt.BlockNumber, BlockHash: receipt.BlockHash, Logs: make([]types.Log, len(receipt.Logs))}
	for i, log := range receipt.Logs {
		if log == nil || log.TxIndex != receipt.TransactionIndex {
			return nil, errors.New("invalid transaction receipt log")
		}
		execution.Logs[i] = *log
	}
	if err := execution.Validate(); err != nil {
		return nil, err
	}
	return execution.Clone(), nil
}
