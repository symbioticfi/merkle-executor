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
	if !m.initialized.Load() {
		return nil, errors.New("transaction manager is not initialized")
	}
	if err := m.reserveSlot(ctx, false); err != nil {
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
	req, submitBy, err := prepare(ctx)
	if err != nil {
		return nil, err
	}
	w := newWork(ctx, req, false)
	if err := m.validateRequest(w.req); err != nil {
		return nil, err
	}
	submit, cancel := withOptionalDeadline(ctx, submitBy)
	defer cancel()
	handoff, stop := withOptionalDeadline(submit, req.Deadline)
	defer stop()
	if err := handoff.Err(); err != nil {
		return nil, err
	}
	w.initialDeadline, _ = handoff.Deadline()
	if err := m.handoff(handoff, w); err != nil {
		return nil, err
	}
	admitted = true
	return w.results, nil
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
	Prepare  func(context.Context, I) (P, error)
	Build    func(context.Context, []P) (Request, error)
	Release  func(P)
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

func (q *BatchQueue[I, P]) sendBatch(ctx context.Context, deferred *[]*batchJob[I, P], first *batchJob[I, P]) []*batchJob[I, P] {
	admission, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(first.ctx, cancel)
	defer stop()

	var window BatchWindow[I, P]
	var request Request
	jobs := []*batchJob[I, P]{first}
	var prepared []P
	results, err := q.manager.SendPrepared(admission, func(work context.Context) (Request, time.Time, error) {
		var err error
		window, err = q.open(work)
		if err != nil {
			return Request{}, time.Time{}, err
		}
		if window.SubmitBy.IsZero() || window.BatchBy.After(window.SubmitBy) || window.Prepare == nil || window.Build == nil {
			return Request{}, time.Time{}, errors.New("invalid batch window")
		}
		if !time.Now().Before(window.SubmitBy) {
			return Request{}, time.Time{}, errBatchCutoff
		}
		begin, end := context.WithDeadline(work, window.SubmitBy)
		defer end()
		if !canJoinBatch(first.ctx, window.SubmitBy) {
			return Request{}, time.Time{}, context.DeadlineExceeded
		}
		member, err := window.Prepare(begin, first.value)
		if err != nil {
			if !time.Now().Before(window.SubmitBy) && first.ctx.Err() == nil {
				return Request{}, time.Time{}, errBatchCutoff
			}
			return Request{}, time.Time{}, err
		}
		prepared = append(prepared, member)
		request, err = window.Build(begin, prepared)
		if err != nil {
			return Request{}, time.Time{}, err
		}
		for len(prepared) < q.maxBatch && time.Now().Before(window.BatchBy) {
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
			nextValue, err := window.Prepare(memberCtx, next.value)
			candidate := prepared
			var combined Request
			if err == nil {
				candidate = append(prepared, nextValue)
				combined, err = window.Build(memberCtx, candidate)
			}
			stopWaiting()
			stopMember()
			if next.ctx.Err() != nil {
				releaseBatch(window.Release, candidate[len(prepared):])
				continue
			}
			if err != nil {
				releaseBatch(window.Release, candidate[len(prepared):])
				*deferred = append([]*batchJob[I, P]{next}, *deferred...)
				break
			}
			jobs, prepared, request = append(jobs, next), candidate, combined
		}
		if !time.Now().Before(window.SubmitBy) {
			return Request{}, time.Time{}, errBatchCutoff
		}
		return request, window.SubmitBy, nil
	})
	stop()
	if err != nil {
		releaseBatch(window.Release, prepared)
		if first.ctx.Err() != nil || errors.Is(err, errBatchCutoff) || (!window.SubmitBy.IsZero() && errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(window.SubmitBy)) {
			return jobs
		}
		for _, job := range jobs {
			job.done <- batchReply[P]{err: err}
		}
		return nil
	}

	var result Result
	select {
	case result = <-results:
	case <-ctx.Done():
		// Existing signed ownership persists in the manager during shutdown.
		return nil
	}
	if result.Reverted() || !result.Included() && !result.Uncertain() {
		releaseBatch(window.Release, prepared)
	}
	if !result.Included() && !result.Uncertain() && (errors.Is(result.Err, context.DeadlineExceeded) || first.ctx.Err() != nil) {
		return jobs
	}
	for i, job := range jobs {
		job.done <- batchReply[P]{result: BatchResult[P]{Value: prepared[i], Request: request, Transaction: result}}
	}
	return nil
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
