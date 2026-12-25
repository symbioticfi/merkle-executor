// Package keeper prepares recipes and owns their process-local execution lifecycle.
package keeper

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

// Sender owns at most one transaction and returns canonical execution evidence.
// Submit errors may leave Busy true: ambiguous submission retains ownership.
type Sender interface {
	Submit(context.Context, transaction.ExecutionRequest) error
	Poll(context.Context) (*transaction.ExecutionResult, error)
	Busy() bool
}
type Planning interface {
	PrepareExecution(context.Context, []Strategy) (ExecutionPlan, error)
	ConfirmedSnapshot(context.Context, provider.Snapshot) (provider.Snapshot, error)
	VerifyConfirmedSnapshot(context.Context, provider.Snapshot) error
}

type settlement struct {
	plan      Plan
	execution *provider.Execution
	done      [][]bool
}

// StrategyError is a failure of one executor. The others go on.
type StrategyError struct {
	Name string
	Err  error
}

func (e *StrategyError) Error() string { return "executor " + e.Name + ": " + e.Err.Error() }
func (e *StrategyError) Unwrap() error { return e.Err }
func (*StrategyError) ownFailure()     {}

// OnlyStrategyFailures reports whether a tick failed for single executors only,
// so that the service itself still works.
func OnlyStrategyFailures(err error) bool {
	if onlyNotReady(err) {
		return true
	}
	// Level by level: errors.As would also find one beside a shared failure.
	for ; err != nil; err = errors.Unwrap(err) {
		if _, own := err.(interface{ ownFailure() }); own {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			return !slices.ContainsFunc(joined.Unwrap(), func(cause error) bool { return !OnlyStrategyFailures(cause) })
		}
		if errors.Unwrap(err) == nil {
			return false
		}
	}
	return true
}

// Keeper is driven explicitly by the host. It never writes state or starts workers.
// Only SetStrategies changes its configuration; use one Keeper per sender.
type Keeper struct {
	Sender           Sender
	Planner          Planning
	Strategies       []Strategy
	Mode             string
	OperationTimeout time.Duration
	Log              logr.Logger
	Observe          func(strategy, outcome string)
	// Confirmed is told about each strategy whose transaction went through.
	Confirmed func(strategy string, hash common.Hash)
	// FeeReady optionally holds ready work until fees are acceptable, for at
	// most MaxFeeWait. Held work counts as idle and is planned again each tick.
	FeeReady   func(context.Context) (bool, error)
	MaxFeeWait time.Duration

	mu          sync.Mutex
	active      *ExecutionPlan
	group       []executionOwner
	settlements map[string]*settlement
	next        map[string]time.Time
	// reverts counts each strategy's consecutive reverted transactions.
	reverts map[string]int
	// failures counts each strategy's consecutive own planning failures.
	failures map[string]int
	// retired strategies only finish work that they own already.
	retired map[string]bool
	// heldSince starts the fee wait and resets once no work is ready.
	heldSince time.Time
}

// Pending reports process-owned transaction or external settlement work.
func (k *Keeper) Pending() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.active != nil || len(k.group) != 0 || len(k.settlements) != 0
}

// SetStrategies replaces what the keeper runs, between two ticks. One that is left
// out while its work is on the way stays until that has finished.
func (k *Keeper) SetStrategies(strategies []Strategy) {
	k.mu.Lock()
	defer k.mu.Unlock()
	next := slices.Clone(strategies)
	names := make(map[string]bool, len(next))
	for _, strategy := range next {
		names[strategy.Config.Name] = true
	}
	k.retired = map[string]bool{}
	for _, strategy := range k.Strategies {
		name := strategy.Config.Name
		if names[name] {
			continue
		}
		if k.owns(name) {
			next = append(next, strategy)
			k.retired[name] = true
			continue
		}
		delete(k.next, name)
		delete(k.reverts, name)
		delete(k.failures, name)
	}
	k.Strategies = next
}

func (k *Keeper) owns(name string) bool {
	plans := make([]*ExecutionPlan, 0, len(k.group)+1)
	if k.active != nil {
		plans = append(plans, k.active)
	}
	for i := range k.group {
		plans = append(plans, &k.group[i].plan)
	}
	for _, plan := range plans {
		for _, member := range plan.Members {
			if member.Name == name {
				return true
			}
		}
	}
	return k.settlements[name] != nil
}

func (k *Keeper) Tick(ctx context.Context) error {
	if !k.mu.TryLock() {
		return errors.New("keeper iteration already running")
	}
	defer k.mu.Unlock()
	if k.Planner == nil || k.OperationTimeout <= 0 {
		return errors.New("planner and positive operation timeout required")
	}
	names := make(map[string]bool, len(k.Strategies))
	for _, strategy := range k.Strategies {
		name := strategy.Config.Name
		if name == "" || names[name] {
			return errors.New("keeper strategy names must be nonempty and unique")
		}
		names[name] = true
	}
	if k.Mode == "simulate" {
		operation, cancel := context.WithTimeout(ctx, k.OperationTimeout)
		defer cancel()
		plan, err := k.Planner.PrepareExecution(operation, k.Strategies)
		idle := onlyNotReady(err)
		if idle {
			// An idle schedule has no envelope. Its individual candidate errors
			// still need to reach the host, including errors joined with idle.
			err = nil
		}
		var failures []error
		selected := make(map[string]bool, len(plan.Members))
		for _, member := range plan.Members {
			selected[member.Name] = true
		}
		for _, s := range k.Strategies {
			name := s.Config.Name
			failure := plan.Failures[name]
			switch {
			case failure != nil:
				k.observe(name, failure)
				if !errors.Is(err, failure) && !onlyNotReady(failure) {
					failures = append(failures, &StrategyError{Name: name, Err: failure})
				}
			case idle:
				k.observe(name, provider.ErrNotReady)
			case err == nil && selected[name]:
				k.observe(name, nil)
			}
		}
		if err == nil && !idle {
			k.Log.Info("execution simulation succeeded", "executors", len(plan.Members))
		}
		return errors.Join(append(failures, err)...)
	}
	if k.Mode != "send" || k.Sender == nil {
		return errors.New("send mode requires a sender")
	}
	if k.next == nil {
		k.next = map[string]time.Time{}
		k.reverts = map[string]int{}
		k.failures = map[string]int{}
		k.settlements = map[string]*settlement{}
	}
	return k.drain(ctx)
}

// drain submits each executor at most once and advances each settlement once.
// Confirmed effects may make idle executors ready; a missing receipt yields.
func (k *Keeper) drain(ctx context.Context) error {
	var failures []error
	visited := map[string]bool{}
	advanced := map[*settlement]bool{}
	healthy := false
	for {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if k.active != nil {
			for _, member := range k.active.Members {
				visited[member.Name] = true
			}
			operation, cancel := context.WithTimeout(ctx, k.OperationTimeout)
			result, err := k.Sender.Poll(operation)
			cancel()
			if err != nil {
				if !k.Sender.Busy() {
					// A canonical older call may supersede this plan without executing it.
					k.active = nil
				}
				failures = append(failures, err)
			} else if result != nil {
				if err = k.complete(result); err != nil {
					failures = append(failures, err)
				}
			}
		} else if len(k.group) == 0 && k.Sender.Busy() {
			return errors.Join(append(failures, errors.New("sender has work without a keeper owner"))...)
		}
		failures = append(failures, k.pollGroup(ctx, visited)...)
		reserved := map[common.Address]bool{}
		for _, strategy := range k.Strategies {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			work := k.settlements[strategy.Config.Name]
			if work == nil {
				continue
			}
			visited[strategy.Config.Name] = true
			if !advanced[work] {
				advanced[work] = true
				err := k.advance(ctx, work)
				if err == nil {
					delete(k.settlements, strategy.Config.Name)
					k.next[strategy.Config.Name] = time.Now().Add(strategy.Config.Interval)
					k.observe(strategy.Config.Name, nil)
				} else if !onlyNotReady(err) {
					failures = append(failures, &StrategyError{Name: strategy.Config.Name, Err: err})
					k.observe(strategy.Config.Name, err)
				}
			}
			if k.settlements[strategy.Config.Name] != nil {
				reserved[work.plan.Snapshot.Account] = true
			}
		}
		// Earlier external tasks progress even while another account owns the signer.
		if k.active != nil || len(k.group) != 0 {
			return errors.Join(failures...)
		}
		var candidates []Strategy
		for _, strategy := range k.Strategies {
			if !visited[strategy.Config.Name] && !k.retired[strategy.Config.Name] && !reserved[common.HexToAddress(strategy.Config.Account)] && !time.Now().Before(k.next[strategy.Config.Name]) {
				candidates = append(candidates, strategy)
			}
		}
		if len(candidates) == 0 {
			return errors.Join(failures...)
		}
		plan, err := k.prepareAndSubmit(ctx, candidates)
		if plan == nil {
			if onlyNotReady(err) {
				for _, strategy := range candidates {
					delete(k.failures, strategy.Config.Name)
					k.observe(strategy.Config.Name, err)
				}
			} else {
				failures = append(failures, err)
			}
			return errors.Join(failures...)
		}
		healthy = healthy || len(plan.Failures) < len(candidates)
		for _, strategy := range candidates {
			failure := plan.Failures[strategy.Config.Name]
			if failure == nil && len(plan.Members) == 0 || onlyNotReady(failure) {
				delete(k.failures, strategy.Config.Name)
			}
			if failure != nil {
				if healthy {
					k.countFailure(strategy, failure)
				}
				visited[strategy.Config.Name] = true
				k.observe(strategy.Config.Name, failure)
				if !errors.Is(err, failure) && !onlyNotReady(failure) {
					failures = append(failures, &StrategyError{Name: strategy.Config.Name, Err: failure})
				}
			}
		}
		for _, member := range plan.Members {
			visited[member.Name] = true
			delete(k.failures, member.Name)
		}
		if err != nil {
			if onlyNotReady(err) {
				for _, member := range plan.Members {
					k.observe(member.Name, err)
				}
				err = nil
			}
			return errors.Join(append(failures, err)...)
		}
	}
}

// Keep preparation and submission under one deadline for the selected bytes.
func (k *Keeper) prepareAndSubmit(ctx context.Context, candidates []Strategy) (*ExecutionPlan, error) {
	operation, cancel := context.WithTimeout(ctx, k.OperationTimeout)
	defer cancel()
	if err := operation.Err(); err != nil {
		return nil, err
	}
	plan, err := k.Planner.PrepareExecution(operation, candidates)
	if err != nil {
		if onlyNotReady(err) {
			k.heldSince = time.Time{}
		}
		if len(plan.Failures) > 0 {
			return &plan, err
		}
		return nil, err
	}
	if err = validateExecutionComposition(plan, candidates); err != nil {
		return &plan, err
	}
	if err = k.holdForFees(operation); err != nil {
		return &plan, err
	}
	if sender, ok := k.Sender.(transaction.ExecutionGroupSender); ok {
		return k.submitGroup(operation, sender, candidates, plan)
	}
	to, data, err := plan.Transaction()
	if err != nil {
		return &plan, err
	}
	// Capture ownership before submission: a timeout can follow a successful send.
	frozen := freezeExecution(plan)
	k.active = &frozen
	err = k.Sender.Submit(operation, transaction.ExecutionRequest{To: to, Data: data})
	if err != nil && !k.Sender.Busy() {
		k.active = nil
	}
	return &plan, err
}

// An expired wait stays expired until no work is ready, so later envelopes of
// the same work are not held again.
func (k *Keeper) holdForFees(ctx context.Context) error {
	if k.FeeReady == nil || !k.heldSince.IsZero() && time.Since(k.heldSince) >= k.MaxFeeWait {
		return nil
	}
	ready, err := k.FeeReady(ctx)
	if err != nil || ready {
		return err
	}
	if k.heldSince.IsZero() {
		k.heldSince = time.Now()
		k.Log.Info("holding ready work for lower fees", "maxWait", k.MaxFeeWait.String())
	}
	return errors.Errorf("%w: waiting for lower fees", provider.ErrNotReady)
}

func (k *Keeper) complete(result *transaction.ExecutionResult) error {
	done, err := k.completePlan(k.active, result)
	if done {
		k.active = nil
	}
	return err
}

func (k *Keeper) completePlan(plan *ExecutionPlan, result *transaction.ExecutionResult) (bool, error) {
	if result.Hash == (common.Hash{}) || result.Execution == nil || result.Execution.TxHash != result.Hash {
		return false, errors.New("sender returned invalid execution identity")
	}
	if err := result.Execution.Validate(); err != nil {
		return false, err
	}
	var evidence *provider.Execution
	for _, member := range plan.Members {
		if result.Reverted {
			k.reverts[member.Name]++
			interval := k.interval(member.Name)
			// The backoff cap must never shorten a longer strategy interval.
			k.next[member.Name] = time.Now().Add(max(interval, revertBackoff(interval, k.reverts[member.Name])))
			k.observe(member.Name, errors.New("execution reverted"))
			continue
		}
		delete(k.reverts, member.Name)
		if k.Confirmed != nil {
			k.Confirmed(member.Name, result.Hash)
		}
		work := &settlement{plan: member.Plan, done: make([][]bool, len(member.Plan.Outputs))}
		for i, group := range member.Plan.Outputs {
			for _, out := range group {
				if out.Task != nil {
					// Keep one private receipt per envelope. Each task receives a clone.
					if evidence == nil {
						evidence = result.Execution.Clone()
					}
					work.execution = evidence
					work.done[i] = make([]bool, len(group))
					break
				}
			}
		}
		k.settlements[member.Name] = work
	}
	if result.Reverted {
		var failures []error
		for _, member := range plan.Members {
			failures = append(failures, &StrategyError{Name: member.Name, Err: errors.New("executor transaction reverted; it is retried after a backoff")})
		}
		return true, errors.Join(failures...)
	}
	return true, nil
}

// A revert after a passing simulation usually means state moved before inclusion, so the
// strategy is retried. The delay doubles with each consecutive revert so a recipe that keeps
// reverting cannot spend gas every interval.
const (
	minRevertBackoff = time.Minute
	maxRevertBackoff = time.Hour
)

// One that can't be prepared usually needs somebody to change something. After a
// few tries it waits, so that it doesn't take the time of the others. Only counted
// while another one works: when all of them fail, it is the network.
const patience = 5

func (k *Keeper) countFailure(strategy Strategy, failure error) {
	if onlyNotReady(failure) || errors.Is(failure, errPermissionSource) || errors.Is(failure, context.DeadlineExceeded) {
		return
	}
	name := strategy.Config.Name
	k.failures[name]++
	if late := k.failures[name] - patience; late >= 0 {
		k.next[name] = time.Now().Add(max(strategy.Config.Interval, revertBackoff(0, late+1)))
	}
}

func revertBackoff(interval time.Duration, reverts int) time.Duration {
	delay := max(interval, minRevertBackoff)
	for i := 1; i < reverts && delay < maxRevertBackoff; i++ {
		delay *= 2
	}
	return min(delay, maxRevertBackoff)
}

func (k *Keeper) interval(name string) time.Duration {
	for _, strategy := range k.Strategies {
		if strategy.Config.Name == name {
			return strategy.Config.Interval
		}
	}
	return 0
}

func (k *Keeper) advance(ctx context.Context, work *settlement) error {
	if work.execution == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, k.OperationTimeout)
	defer cancel()
	original := work.plan.Snapshot
	original.Execution = work.execution.Clone()
	snapshot, err := k.Planner.ConfirmedSnapshot(ctx, original)
	if err != nil {
		return err
	}
	done := true
	for i, group := range work.plan.Outputs {
		for j, out := range group {
			if out.Task == nil || work.done[i][j] {
				continue
			}
			progress, err := out.Task.Advance(ctx, cloneSnapshot(snapshot))
			if err != nil {
				return err
			}
			if err = k.Planner.VerifyConfirmedSnapshot(ctx, snapshot); err != nil {
				return err
			}
			work.done[i][j] = progress.Done
			if progress.Done {
				k.Log.Info("external task finished", "executor", snapshot.Executor.Hex(), "outcome", progress.Outcome, "reference", progress.Reference)
			}
			done = done && progress.Done
		}
	}
	if !done {
		return provider.ErrNotReady
	}
	return nil
}

// Wrapped idle errors are normal scheduling outcomes. A joined error can also
// contain an independent failure that must reach the observer and host.
func onlyNotReady(err error) bool {
	if !errors.Is(err, provider.ErrNotReady) {
		return false
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		for _, cause := range joined.Unwrap() {
			if !onlyNotReady(cause) {
				return false
			}
		}
	}
	return true
}

func (k *Keeper) observe(name string, err error) {
	outcome := "ok"
	if onlyNotReady(err) {
		outcome = "idle"
	} else if err != nil {
		outcome = "error"
		k.Log.Error(err, "strategy iteration failed", "strategy", name)
	}
	if k.Observe != nil {
		k.Observe(name, outcome)
	}
}
