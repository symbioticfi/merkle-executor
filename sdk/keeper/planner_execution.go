package keeper

import (
	"cmp"
	"context"
	"maps"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

// PrepareExecution selects one envelope. Executors that name different callers
// can't share one, so each caller's group is prepared alone, in configured order,
// until one has work. A slow or broken group leaves the others their time.
func (p *Planner) PrepareExecution(ctx context.Context, strategies []Strategy) (ExecutionPlan, error) {
	var callers []common.Address
	groups := map[common.Address][]Strategy{}
	for _, strategy := range strategies {
		caller := strategy.Caller
		if caller == (common.Address{}) {
			caller = p.Caller
		}
		if groups[caller] == nil {
			callers = append(callers, caller)
		}
		groups[caller] = append(groups[caller], strategy)
	}
	one := *p
	if len(callers) < 2 {
		if len(callers) == 1 {
			one.Caller = callers[0]
		}
		return one.prepareExecution(ctx, strategies)
	}
	failures := map[string]error{}
	for i, caller := range callers {
		one.Caller = caller
		group, cancel := shareOf(ctx, len(callers)-i)
		plan, err := one.prepareExecution(group, groups[caller])
		late := group.Err() != nil && ctx.Err() == nil
		cancel()
		maps.Copy(failures, plan.Failures)
		if err == nil {
			plan.Failures = failures
			return plan, nil
		}
		if ctx.Err() != nil {
			return plan, err
		}
		if late {
			for _, strategy := range groups[caller] {
				failures[cmp.Or(strategy.Config.Name, strategy.Config.Executor)] = err
			}
		} else if len(plan.Failures) == 0 && !onlyNotReady(err) {
			return plan, err
		}
	}
	if len(failures) == 0 {
		return ExecutionPlan{}, provider.ErrNotReady
	}
	return ExecutionPlan{Failures: failures}, candidateFailures(failures)
}

func shareOf(ctx context.Context, parts int) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || parts < 2 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(parts))
}

// prepareExecution authenticates candidates of one caller together and validates
// one selected envelope. Independent reads batch across executors; EVM effects
// retain order.
func (p *Planner) prepareExecution(ctx context.Context, strategies []Strategy) (ExecutionPlan, error) {
	var batch ExecutionPlan
	if p.ChainID == nil || p.ChainID.Sign() <= 0 || p.ChainID.BitLen() > 256 {
		return batch, errors.New("positive uint256 chain ID required")
	}
	if len(strategies) == 0 {
		return batch, provider.ErrNotReady
	}
	strategies = slices.Clone(strategies)
	names := make(map[string]int, len(strategies))
	for i := range strategies {
		if strategies[i].Config.Name == "" {
			strategies[i].Config.Name = strategies[i].Config.Executor
		}
		name := strategies[i].Config.Name
		if _, exists := names[name]; name == "" || exists {
			return batch, errors.New("planner strategy names must be nonempty and unique")
		}
		names[name] = i
	}
	failures := map[string]error{}
	executors, accounts := make([]common.Address, len(strategies)), make([]common.Address, len(strategies))
	for i, s := range strategies {
		executors[i] = common.HexToAddress(s.Config.Executor)
		accounts[i] = common.HexToAddress(s.Config.Account)
	}
	discovered, err := recipes.DiscoverCandidates(ctx, p.Chain, executors, accounts, p.Caller, recipes.PreparationOptions{ChainID: p.ChainID, Cache: p.RecipeCache})
	if err != nil {
		return batch, err
	}
	reader, supportsBatch := p.Chain.(recipes.BatchReader)
	atomic := false
	var block *big.Int
	for i, result := range discovered {
		if result.Err != nil {
			failures[strategies[i].Config.Name] = result.Err
			continue
		}
		discovered[i].Prepared.Snapshot.MinimumMove = strategies[i].Config.MinimumMove
		if block == nil {
			block = new(big.Int).SetUint64(result.Prepared.Snapshot.BlockNumber)
		}
	}
	batch.Failures = failures
	if block == nil {
		return batch, candidateFailures(failures)
	}
	forwarded := p.Sender != (common.Address{}) && p.Sender != p.Caller
	if supportsBatch && len(strategies) > 1 {
		// AccessManager's own multicall needs no delegated account.
		atomic = forwarded
		if !forwarded {
			atomic, err = recipes.SupportsDelegatedBatch(ctx, reader, p.Caller, block)
			if err != nil {
				return batch, err
			}
		}
	}
	header, err := p.Chain.HeaderByNumber(ctx, block)
	if err != nil {
		return batch, err
	}
	if err = protocolio.CheckHeader(header, block); err != nil {
		return batch, err
	}
	gasLimit := p.MaxGas
	if gasLimit == 0 {
		gasLimit = params.MaxTxGas
	}
	gasLimit = min(gasLimit, header.GasLimit)
	type treeKey struct {
		account common.Address
		root    common.Hash
		path    string
	}
	type treeResult struct {
		tree *recipes.Tree
		err  error
	}
	trees := map[treeKey]treeResult{}
	var selected []recipes.PreparedRecipe
	reserved := map[common.Address]bool{}
	composition := newExecutionComposition()
	for i, strategy := range strategies {
		if err := ctx.Err(); err != nil {
			return ExecutionPlan{}, err
		}
		if discovered[i].Err != nil {
			continue
		}
		if admitted, blocked := reserved[accounts[i]]; blocked {
			if admitted {
				continue
			}
			// Admit provisional reservations before they exclude sibling executors.
			fitted, fitErr := p.fit(ctx, batch, selected, strategies, nil)
			if fitErr != nil && !onlyNotReady(fitErr) && len(fitted.Failures) == 0 {
				return ExecutionPlan{}, fitErr
			}
			batch = fitted
			batch.Failures = failures
			selected = selected[:len(batch.Members)]
			composition = newExecutionComposition()
			clear(reserved)
			for _, member := range batch.Members {
				if err = composition.add(member.Plan, strategies[names[member.Name]]); err != nil {
					return ExecutionPlan{}, err
				}
				for _, group := range member.Plan.Outputs {
					for _, out := range group {
						if out.Task != nil {
							reserved[member.Plan.Snapshot.Account] = true
						}
					}
				}
			}
			if reserved[accounts[i]] {
				continue
			}
		}
		snap := discovered[i].Prepared.Snapshot
		key := treeKey{snap.Account, snap.Root, strategy.Config.Tree}
		artifact, found := trees[key]
		if !found {
			artifact.tree, artifact.err = p.permissionTree(ctx, strategy.Config.Tree, snap)
			trees[key] = artifact
		}
		if artifact.err != nil {
			failures[strategy.Config.Name] = artifact.err
			continue
		}
		plan, repeat, buildErr := p.buildPlan(ctx, strategy, snap, recipes.CloneRecipe(discovered[i].Prepared.Recipe), recipes.CloneTree(artifact.tree))
		if onlyNotReady(buildErr) {
			continue
		}
		if buildErr != nil {
			failures[strategy.Config.Name] = buildErr
			continue
		}
		if repeat && supportsBatch {
			repeated, batchErr := recipes.BatchExecution(ctx, reader, plan.Recipe, plan.Calldata, gasLimit)
			err = batchErr
			if onlyNotReady(err) {
				if !atomic {
					continue
				}
				// Earlier members may fund an otherwise idle recipe.
				err = nil
			} else if err == nil {
				plan.Calldata = repeated
			}
			if err != nil {
				failures[strategy.Config.Name] = err
				continue
			}
		}
		name := strategy.Config.Name
		if err = composition.add(plan, strategy); err != nil {
			if len(batch.Members) > 0 {
				continue
			}
			failures[strategy.Config.Name] = err
			continue
		}
		batch.To = p.Caller
		batch.Sender = p.Sender
		batch.Members = append(batch.Members, PlanMember{Name: name, Plan: plan})
		selected = append(selected, discovered[i].Prepared)
		for _, group := range plan.Outputs {
			for _, out := range group {
				if out.Task != nil {
					reserved[snap.Account] = false
				}
			}
		}
		if !atomic {
			if !forwarded {
				batch.To = snap.Executor
			}
			err = p.validateExecution(ctx, &batch, selected)
			if onlyNotReady(err) {
				batch = ExecutionPlan{Failures: failures}
				selected = nil
				composition = newExecutionComposition()
				clear(reserved)
				continue
			}
			if err == nil {
				return batch, nil
			}
			fitted, fitErr := p.fit(ctx, batch, selected, strategies, err)
			var member *recipes.MemberError
			if fitErr == nil {
				return fitted, nil
			}
			if !recipes.BatchRejected(fitErr) && !errors.As(fitErr, &member) {
				return ExecutionPlan{}, fitErr
			}
			failures[strategy.Config.Name] = fitErr
			batch = ExecutionPlan{Failures: failures}
			selected = nil
			composition = newExecutionComposition()
			clear(reserved)
		}
	}
	if err := ctx.Err(); err != nil {
		return ExecutionPlan{}, err
	}
	if len(batch.Members) == 0 {
		if len(failures) > 0 {
			return batch, candidateFailures(failures)
		}
		return batch, provider.ErrNotReady
	}
	return p.fit(ctx, batch, selected, strategies, nil)
}

func candidateFailures(failures map[string]error) error {
	var joined []error
	for name, err := range failures {
		joined = append(joined, &StrategyError{Name: name, Err: err})
	}
	return errors.Join(joined...)
}

func (p *Planner) fit(ctx context.Context, batch ExecutionPlan, selected []recipes.PreparedRecipe, strategies []Strategy, prior error) (ExecutionPlan, error) {
	// Keep the untested suffix while probing shorter prefixes. Once a member
	// is specifically rejected, its siblings can be admitted without it.
	candidates := batch.Members
	outerTarget := batch.To
	for count := len(candidates); count > 0; {
		if err := ctx.Err(); err != nil {
			return ExecutionPlan{}, err
		}
		batch.Members = candidates[:count]
		batch.To = outerTarget
		if len(batch.Members) == 1 && (p.Sender == (common.Address{}) || p.Sender == p.Caller) {
			batch.To = batch.Members[0].Plan.Snapshot.Executor
		}
		err := prior
		prior = nil
		if err == nil {
			err = p.validateExecution(ctx, &batch, selected[:count])
		}
		if err == nil {
			return batch, nil
		}
		var member *recipes.MemberError
		if errors.As(err, &member) && member.Index >= 0 && member.Index < len(batch.Members) {
			indices := member.Indices
			if len(indices) == 0 {
				indices = []int{member.Index}
			}
			drop := make(map[int]bool, len(indices))
			for _, index := range indices {
				drop[index] = true
			}
			members, prepared := candidates[:0], selected[:0]
			for i, entry := range candidates {
				if drop[i] && !onlyNotReady(err) {
					if batch.Failures == nil {
						batch.Failures = map[string]error{}
					}
					batch.Failures[entry.Name] = err
				}
				if !drop[i] {
					members = append(members, entry)
					prepared = append(prepared, selected[i])
				}
			}
			candidates, selected = members, prepared
			count = len(candidates)
			continue
		}
		if !recipes.BatchRejected(err) {
			return ExecutionPlan{}, err
		}
		if len(batch.Members) > 1 {
			// EVM prefixes need not be monotone; test descending prefixes to retain
			// the largest passing configured-order prefix within the operation budget.
			count--
			continue
		}
		plan := &batch.Members[0].Plan
		entries, e := recipes.Executions(plan.Calldata)
		if e != nil || len(entries) < 2 {
			if batch.Failures == nil {
				batch.Failures = map[string]error{}
			}
			batch.Failures[batch.Members[0].Name] = err
			// Keep selected's backing array aligned for provisional reservations.
			candidates = slices.Delete(candidates, 0, 1)
			selected = slices.Delete(selected, 0, 1)
			count = len(candidates)
			continue
		}
		entries = entries[:len(entries)-1]
		if len(entries) == 1 {
			plan.Calldata = entries[0]
		} else {
			plan.Calldata, e = recipes.Multicall(entries)
			if e != nil {
				return ExecutionPlan{}, e
			}
		}
		for i, group := range plan.Outputs {
			if len(group) > 1 {
				plan.Outputs[i] = group[:len(entries)]
			}
		}
		if e = validateExecutionComposition(batch, strategies); e != nil {
			return ExecutionPlan{}, e
		}
	}
	if len(batch.Failures) != 0 {
		return ExecutionPlan{Failures: batch.Failures}, candidateFailures(batch.Failures)
	}
	return ExecutionPlan{}, provider.ErrNotReady
}

func (p *Planner) validateExecution(ctx context.Context, batch *ExecutionPlan, selected []recipes.PreparedRecipe) error {
	calls, leaves, witnesses := batch.validation()
	validate := func(calls []recipes.ExecutorCall) error {
		return recipes.ValidatePreparedBatchForSender(ctx, p.Chain, selected, calls, leaves, witnesses, p.Caller, p.Sender, p.MaxGas)
	}
	var compact []recipes.ExecutorCall
	for i, member := range batch.Members {
		outputs := member.Plan.Outputs
		if len(outputs) != 1 || len(outputs[0]) != 1 || len(outputs[0][0].Actions) != 0 {
			continue
		}
		data, err := recipes.CompactRuntimeBefore(calls[i].Data, outputs[0][0].CompactBefore)
		if err != nil {
			return err
		}
		if data != nil {
			if compact == nil {
				compact = slices.Clone(calls)
			}
			compact[i].Data = data
		}
	}
	if compact != nil {
		err := validate(compact)
		if err == nil {
			for i := range compact {
				batch.Members[i].Plan.Calldata = compact[i].Data
			}
			return nil
		}
		if !recipes.BatchRejected(err) || ctx.Err() != nil {
			return err
		}
	}
	return validate(calls)
}

func (b ExecutionPlan) validation() ([]recipes.ExecutorCall, [][]common.Hash, []map[uint]string) {
	calls := make([]recipes.ExecutorCall, len(b.Members))
	leaves := make([][]common.Hash, len(b.Members))
	witnesses := make([]map[uint]string, len(b.Members))
	for i, m := range b.Members {
		calls[i] = recipes.ExecutorCall{Executor: m.Plan.Snapshot.Executor, Data: m.Plan.Calldata}
		leaves[i] = m.Plan.Leaves
		witnesses[i] = m.Plan.Results
	}
	return calls, leaves, witnesses
}

// Validate selected plans in linear time, including transaction-wide receipt ownership.
func validateExecutionComposition(batch ExecutionPlan, strategies []Strategy) error {
	configured := make(map[string]Strategy, len(strategies))
	for _, strategy := range strategies {
		configured[strategy.Config.Name] = strategy
	}
	composition := newExecutionComposition()
	for _, member := range batch.Members {
		strategy, ok := configured[member.Name]
		if !ok {
			return errors.New("batch contains an unconfigured strategy")
		}
		if err := composition.add(member.Plan, strategy); err != nil {
			return err
		}
	}
	return nil
}
