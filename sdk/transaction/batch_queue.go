package transaction

import (
	"context"
	"sync"
	"time"

	"github.com/go-errors/errors"
)

// SendPrepared reserves the signer's lane before calling prepare. SubmitBy
// bounds initial signing and broadcast; Request.Deadline bounds confirmation.
// A non-nil error means the request was not handed to the transaction worker.
func (m *Manager) SendPrepared(ctx context.Context, prepare func(context.Context) (Request, time.Time, error)) (<-chan Result, error) {
	results, err := m.SendPreparedGroup(ctx, func(ctx context.Context) ([]Request, time.Time, error) {
		req, cutoff, err := prepare(ctx)
		return []Request{req}, cutoff, err
	})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// SendPreparedGroup reserves one signing lane for independent ordered requests.
// Multiple requests require a submission cutoff and individual confirmation
// deadlines. Results are returned in request order with individual receipts.
func (m *Manager) SendPreparedGroup(ctx context.Context, prepare func(context.Context) ([]Request, time.Time, error)) ([]<-chan Result, error) {
	works, err := m.sendPreparedGroup(ctx, false, prepare)
	if err != nil {
		return nil, err
	}
	results := make([]<-chan Result, len(works))
	for i, w := range works {
		results[i] = w.results
	}
	return results, nil
}

func (m *Manager) sendPreparedGroup(ctx context.Context, strict bool, prepare func(context.Context) ([]Request, time.Time, error)) ([]*work, error) {
	if !m.initialized.Load() {
		return nil, errors.New("transaction manager is not initialized")
	}
	if err := m.reserveSlot(ctx, strict); err != nil {
		return nil, err
	}
	admitted := false
	defer func() {
		if !admitted {
			m.releaseSlot()
		}
	}()
	if err := m.waitForAttemptCapacity(ctx); err != nil {
		return nil, err
	}
	requests, submitBy, err := prepare(ctx)
	if err != nil {
		return nil, err
	}
	if len(requests) == 0 || len(requests) > maxSameBlockTransactions {
		return nil, errors.New("invalid count for prepared transactions")
	}
	if len(requests) > 1 && submitBy.IsZero() {
		return nil, errors.New("same-block transactions require a submission cutoff")
	}
	cutoff := submitBy
	works := make([]*work, len(requests))
	for i, req := range requests {
		if !strict && len(requests) > 1 && req.Deadline.IsZero() {
			return nil, errors.New("same-block transactions require confirmation deadlines")
		}
		if err := m.validateRequest(req); err != nil {
			return nil, err
		}
		if !req.Deadline.IsZero() && (cutoff.IsZero() || req.Deadline.Before(cutoff)) {
			cutoff = req.Deadline
		}
		works[i] = newWork(ctx, req, strict)
	}
	handoff, cancel := withOptionalDeadline(ctx, cutoff)
	defer cancel()
	if err := handoff.Err(); err != nil {
		return nil, err
	}
	for _, w := range works {
		w.initialDeadline, _ = handoff.Deadline()
	}
	works[0].following = works[1:]
	if err := m.handoff(handoff, works[0]); err != nil {
		return nil, err
	}
	admitted = true
	return works, nil
}

func (m *Manager) waitForAttemptCapacity(ctx context.Context) error {
	if !m.full.Load() {
		return ctx.Err()
	}
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for m.full.Load() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		case <-m.stopping:
			return ErrStopped
		}
	}
	return ctx.Err()
}

// BatchWindow is opened after the SDK grants the lane. Prepare and Build run
// serially for this window. Build may be called again with more members and
// must leave previous members and requests intact. Release unwinds successful
// preparations excluded from the batch, proven reverted or never signed.
type BatchWindow[I, P any] struct {
	SubmitBy time.Time
	BatchBy  time.Time
	// SeparateTransactions lets individually buildable, independent jobs use
	// separate consecutive nonces when they cannot share one call.
	SeparateTransactions bool
	Prepare              func(context.Context, I) (P, error)
	Build                func(context.Context, []P) (Request, error)
	Release              func(P)
}

// BatchResult carries the member's prepared value and the shared transaction outcome.
type BatchResult[P any] struct {
	Value       P
	Request     Request
	Transaction Result
}

type batchJob[I, P any] struct {
	ctx   context.Context
	value I
	done  chan batchReply[P]
}

type batchReply[P any] struct {
	result BatchResult[P]
	err    error
}

// BatchQueue admits deadline-bound jobs and combines immediately available
// compatible work. Run owns the queue and must be started by the host.
type BatchQueue[I, P any] struct {
	manager  *Manager
	jobs     chan *batchJob[I, P]
	maxBatch int
	open     func(context.Context) (BatchWindow[I, P], error)
	start    sync.Once
	stopped  chan struct{}
}

func NewBatchQueue[I, P any](manager *Manager, maxQueued, maxBatch int, open func(context.Context) (BatchWindow[I, P], error)) *BatchQueue[I, P] {
	return &BatchQueue[I, P]{
		manager: manager, jobs: make(chan *batchJob[I, P], max(1, maxQueued)),
		maxBatch: max(1, maxBatch), open: open, stopped: make(chan struct{}),
	}
}

func (q *BatchQueue[I, P]) Send(ctx context.Context, value I) (BatchResult[P], error) {
	if err := ctx.Err(); err != nil {
		return BatchResult[P]{}, err
	}
	job := &batchJob[I, P]{ctx: ctx, value: value, done: make(chan batchReply[P], 1)}
	select {
	case q.jobs <- job:
	case <-ctx.Done():
		return BatchResult[P]{}, ctx.Err()
	case <-q.stopped:
		return BatchResult[P]{}, ErrStopped
	}
	select {
	case reply := <-job.done:
		return reply.result, reply.err
	case <-ctx.Done():
		return BatchResult[P]{}, ctx.Err()
	case <-q.stopped:
		return BatchResult[P]{}, ErrStopped
	}
}

func (q *BatchQueue[I, P]) Run(ctx context.Context) {
	q.start.Do(func() { q.run(ctx) })
}

func (q *BatchQueue[I, P]) run(ctx context.Context) {
	defer close(q.stopped)
	var deferred []*batchJob[I, P]
	for ctx.Err() == nil {
		first := q.pop(&deferred)
		if first == nil {
			select {
			case first = <-q.jobs:
			case <-ctx.Done():
				return
			}
		}
		if first.ctx.Err() == nil {
			retry := q.sendBatch(ctx, &deferred, first)
			deferred = append(retry, deferred...)
		}
	}
}

var errBatchCutoff = errors.New("batch missed its submission cutoff")

type batchTx[I, P any] struct {
	request Request
	jobs    []*batchJob[I, P]
	values  []P
}

func (q *BatchQueue[I, P]) sendBatch(ctx context.Context, deferred *[]*batchJob[I, P], first *batchJob[I, P]) []*batchJob[I, P] {
	admission, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(first.ctx, cancel)
	defer stop()

	var window BatchWindow[I, P]
	var txs []batchTx[I, P]
	results, err := q.manager.SendPreparedGroup(admission, func(work context.Context) ([]Request, time.Time, error) {
		var err error
		window, err = q.open(work)
		if err != nil {
			return nil, time.Time{}, err
		}
		if window.SubmitBy.IsZero() || window.BatchBy.After(window.SubmitBy) || window.Prepare == nil || window.Build == nil {
			return nil, time.Time{}, errors.New("invalid batch window")
		}
		if !time.Now().Before(window.SubmitBy) {
			return nil, time.Time{}, errBatchCutoff
		}
		if !canJoinBatch(first.ctx, window.SubmitBy) {
			return nil, time.Time{}, context.DeadlineExceeded
		}
		begin, end := context.WithDeadline(work, window.SubmitBy)
		defer end()
		member, err := window.Prepare(begin, first.value)
		if err != nil {
			if !time.Now().Before(window.SubmitBy) && first.ctx.Err() == nil {
				return nil, time.Time{}, errBatchCutoff
			}
			return nil, time.Time{}, err
		}
		initial := batchTx[I, P]{jobs: []*batchJob[I, P]{first}, values: []P{member}}
		initial.request, err = window.Build(begin, initial.values)
		txs = append(txs, initial)
		if err != nil {
			return nil, time.Time{}, err
		}

		for count := 1; count < q.maxBatch && time.Now().Before(window.BatchBy); {
			next := q.pop(deferred)
			if next == nil {
				break
			}
			if !canJoinBatch(next.ctx, window.SubmitBy) {
				next.done <- batchReply[P]{err: context.DeadlineExceeded}
				continue
			}
			memberCtx, stopMember := context.WithDeadline(work, window.BatchBy)
			stopWaiting := context.AfterFunc(next.ctx, stopMember)
			value, prepErr := window.Prepare(memberCtx, next.value)
			var envelope batchTx[I, P]
			var index int
			if prepErr == nil {
				index, envelope, err = placeBatchMember(memberCtx, window, txs, next, value)
			} else {
				err = prepErr
			}
			stopWaiting()
			stopMember()
			if err != nil || next.ctx.Err() != nil {
				if prepErr == nil {
					releaseBatch(window.Release, []P{value})
				}
				if next.ctx.Err() != nil {
					continue
				}
				*deferred = append([]*batchJob[I, P]{next}, *deferred...)
				break
			}
			if index == len(txs) {
				txs = append(txs, envelope)
			} else {
				txs[index] = envelope
			}
			count++
		}
		if !time.Now().Before(window.SubmitBy) {
			return nil, time.Time{}, errBatchCutoff
		}
		requests := make([]Request, len(txs))
		for i, tx := range txs {
			requests[i] = tx.request
		}
		return requests, window.SubmitBy, nil
	})
	stop()
	if err != nil {
		if len(txs) == 0 {
			txs = append(txs, batchTx[I, P]{jobs: []*batchJob[I, P]{first}})
		}
		retry := first.ctx.Err() != nil || errors.Is(err, errBatchCutoff) ||
			(!window.SubmitBy.IsZero() && errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(window.SubmitBy))
		var jobs []*batchJob[I, P]
		for _, tx := range txs {
			releaseBatch(window.Release, tx.values)
			if retry {
				jobs = append(jobs, tx.jobs...)
			} else {
				for _, job := range tx.jobs {
					job.done <- batchReply[P]{err: err}
				}
			}
		}
		return jobs
	}

	return completeBatch(ctx, first.ctx, window, txs, results)
}

func placeBatchMember[I, P any](ctx context.Context, window BatchWindow[I, P], txs []batchTx[I, P], job *batchJob[I, P], value P) (int, batchTx[I, P], error) {
	for i, tx := range txs {
		values := append(tx.values, value)
		req, err := window.Build(ctx, values)
		if err == nil {
			return i, batchTx[I, P]{request: req, jobs: append(tx.jobs, job), values: values}, nil
		}
	}
	if window.SeparateTransactions && len(txs) < maxSameBlockTransactions && ctx.Err() == nil {
		values := []P{value}
		req, err := window.Build(ctx, values)
		return len(txs), batchTx[I, P]{request: req, jobs: []*batchJob[I, P]{job}, values: values}, err
	}
	return 0, batchTx[I, P]{}, errors.New("item does not fit the signing batch")
}

func completeBatch[I, P any](ctx, first context.Context, window BatchWindow[I, P], txs []batchTx[I, P], results []<-chan Result) []*batchJob[I, P] {
	type outcome struct {
		index  int
		result Result
	}
	ready := make(chan outcome, len(results))
	for i, result := range results {
		go func() {
			select {
			case v := <-result:
				ready <- outcome{i, v}
			case <-ctx.Done():
			}
		}()
	}
	var retry []*batchJob[I, P]
	for range results {
		var done outcome
		select {
		case done = <-ready:
		case <-ctx.Done():
			return nil
		}
		tx, result := txs[done.index], done.result
		unsigned := !result.Included() && !result.Uncertain()
		if result.Reverted() || unsigned {
			releaseBatch(window.Release, tx.values)
		}
		if unsigned && (first.Err() != nil || errors.Is(result.Err, context.DeadlineExceeded) || result.NotAdmitted && errors.Is(result.Err, ErrBusy)) {
			retry = append(retry, tx.jobs...)
			continue
		}
		for i, job := range tx.jobs {
			job.done <- batchReply[P]{result: BatchResult[P]{Value: tx.values[i], Request: tx.request, Transaction: result}}
		}
	}
	return retry
}

func canJoinBatch(ctx context.Context, submitBy time.Time) bool {
	deadline, timed := ctx.Deadline()
	return ctx.Err() == nil && (!timed || submitBy.Before(deadline))
}

func releaseBatch[P any](release func(P), prepared []P) {
	if release != nil {
		for _, member := range prepared {
			release(member)
		}
	}
}

func (q *BatchQueue[I, P]) pop(deferred *[]*batchJob[I, P]) *batchJob[I, P] {
	if len(*deferred) != 0 {
		next := (*deferred)[0]
		*deferred = (*deferred)[1:]
		return next
	}
	select {
	case job := <-q.jobs:
		return job
	default:
		return nil
	}
}
