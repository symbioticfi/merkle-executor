package keeper

import (
	"context"
	"maps"
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"

	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type Backend interface {
	CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	HeaderByHash(context.Context, common.Hash) (*types.Header, error)
	FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error)
}

type Strategy struct {
	Config    Config
	Providers []Provider
	Caller    common.Address // Zero uses the planner's Caller.
}

type Plan struct {
	Snapshot provider.Snapshot   `json:"snapshot"`
	Recipe   recipes.Snapshot    `json:"recipe"`
	Calldata hexutil.Bytes       `json:"calldata"`
	Leaves   []common.Hash       `json:"leaves"`
	Outputs  [][]provider.Output `json:"outputs"`
	Results  map[uint]string     `json:"results,omitempty"`
}

// PermissionSource supplies encoded artifacts; the SDK validates every leaf and
// proof itself. Errors must omit credentials, URLs and remote payloads.
// It is called only during preparation; pending RAM tasks retain their identity.
type PermissionSource interface {
	PermissionTree(context.Context, *big.Int, recipes.Snapshot) ([]byte, error)
}

type Planner struct {
	PermissionSource PermissionSource
	Chain            Backend
	ChainID          *big.Int
	Caller           common.Address
	Sender           common.Address // Zero uses Caller; otherwise route through its AccessManager.
	Confirmations    uint64
	MaxGas           uint64 // Zero uses the conservative 16,777,216 gas budget.
	RecipeCache      *recipes.RecipeCache
}

func (p *Planner) Prepare(ctx context.Context, strategy Strategy) (Plan, error) {
	batch, err := p.PrepareExecution(ctx, []Strategy{strategy})
	if len(batch.Members) == 0 {
		return Plan{}, err
	}
	return batch.Members[0].Plan, err
}

// buildPlan fills authorized data only. The caller owns discovery and final admission.
func (p *Planner) buildPlan(ctx context.Context, strategy Strategy, snap recipes.Snapshot, recipe recipes.Recipe, tree *recipes.Tree) (Plan, bool, error) {
	var plan Plan
	var err error
	selfContained := false

	if strategy.Config.RecipeHash != "" && snap.RecipeHash != common.HexToHash(strategy.Config.RecipeHash) {
		return plan, false, errors.New("configured recipe hash mismatch")
	}
	if tree.Root != snap.Root {
		return plan, false, errors.New("permission tree does not match active account root")
	}
	if p.PermissionSource != nil && tree.ChainID == nil || tree.ChainID != nil && tree.ChainID.Cmp(p.ChainID) != 0 {
		return plan, false, errors.New("permission tree chain mismatch")
	}
	if tree.Account != nil && *tree.Account != snap.Account {
		return plan, false, errors.New("permission tree account mismatch")
	}
	// Constant action sets cannot adapt another execution to changed state.
	// Leave them as one call without probing an identical second execution.
	for _, step := range recipe.Steps {
		if step[0] == recipes.Read || step[0] == recipes.Call {
			selfContained = true
			break
		}
	}
	snap.Sender = p.Sender
	plan.Recipe = snap
	plan.Snapshot = provider.Snapshot{ChainID: new(big.Int).Set(p.ChainID), BlockNumber: new(big.Int).SetUint64(snap.BlockNumber), BlockHash: snap.BlockHash, Timestamp: snap.Timestamp, Executor: snap.Executor, Account: snap.Account, Caller: snap.Caller, Sender: snap.Sender, RecipeHash: snap.RecipeHash, Root: snap.Root}
	inputs := make(map[uint]string)
	derivedInputs := make(map[uint]string)
	actions := make(map[string]hexutil.Bytes)
	var skips []uint
	var expressions []recipes.Value
	owned := make(map[uint]bool)
	inputOwners := make(map[uint]int)
	actionOwners := make(map[string]int)
	requirements := make([]RecipeRequirements, len(strategy.Providers))
	ready := make([]bool, len(strategy.Providers))
	plan.Outputs = make([][]provider.Output, len(strategy.Providers))
	prefix := recipes.PrefixRuntime{Tree: tree, Inputs: inputs, Actions: actions, AvailableInputs: map[uint]bool{}, BlockedActions: map[string]bool{}}
	for i, runtime := range strategy.Providers {
		requirements[i], err = runtime.RecipeRequirements(cloneSnapshot(plan.Snapshot), recipes.CloneRecipe(recipe), recipes.CloneTree(tree))
		if err != nil {
			return plan, false, errors.Errorf("invalid authenticated recipe: %w", err)
		}
		if len(requirements[i].Inputs)+len(requirements[i].Actions)+len(requirements[i].Values)+len(requirements[i].ExclusiveTargets) != 0 {
			selfContained = false
		}
		expressions = append(expressions, requirements[i].Values...)
		for _, index := range requirements[i].Inputs {
			if owned[index] {
				return plan, false, errors.New("multiple providers own the same recipe input")
			}
			owned[index] = true
			inputOwners[index] = i
			if len(requirements[i].Values) == 0 {
				prefix.AvailableInputs[index] = true
			}
		}
		for _, key := range requirements[i].Actions {
			if _, exists := actionOwners[key]; exists {
				return plan, false, errors.New("multiple providers own the same recipe action")
			}
			actionOwners[key] = i
			if len(requirements[i].Values) > 0 {
				prefix.BlockedActions[key] = true
			}
		}
	}
	if err = ValidateRecipeComposition(recipe, tree, requirements); err != nil {
		return plan, false, err
	}
	anchors, err := recipes.AnchoredInputs(recipe, owned)
	if err != nil {
		return plan, false, err
	}
	for _, anchor := range anchors {
		expressions = append(expressions, recipes.EconomicExpressions(anchor)...)
	}
	if err = recipes.ValidatePrefix(recipe, expressions, prefix); err != nil {
		return plan, false, err
	}
	resolve := func(i int, results map[uint]*big.Int) error {
		var outputs []provider.Output
		copyResults := make(map[uint]*big.Int, len(results))
		for index, value := range results {
			copyResults[index] = new(big.Int).Set(value)
		}
		outputs, err = strategy.Providers[i].PrepareRecipe(ctx, cloneSnapshot(plan.Snapshot), recipes.CloneRecipe(recipe), recipes.CloneTree(tree), copyResults)
		if err != nil {
			return errors.Errorf("resolve runtime: %w", err)
		}
		if len(outputs) == 0 {
			return errors.New("provider returned no execution outputs")
		}
		frozen := make([]provider.Output, len(outputs))
		for j, out := range outputs {
			for index := range out.Inputs {
				if owner, declared := inputOwners[index]; !declared || owner != i {
					return errors.Errorf("provider %d returned undeclared input %d", i, index)
				}
			}
			for key := range out.Actions {
				if owner, declared := actionOwners[key]; !declared || owner != i {
					return errors.Errorf("provider %d returned undeclared action", i)
				}
			}
			frozen[j] = out.Clone()
		}
		outputs = frozen
		if err = merge(inputs, actions, &skips, outputs[0]); err != nil {
			return err
		}
		plan.Outputs[i] = outputs
		ready[i] = true
		return nil
	}
	for i := range strategy.Providers {
		if len(requirements[i].Values) == 0 {
			if err = resolve(i, nil); err != nil {
				return plan, false, err
			}
		}
	}
	prefix.SkipSteps = skips
	prefix.AvailableInputs = nil
	resolved, err := recipes.ResolveValuesWithRuntime(ctx, p.Chain, snap, recipe, expressions, prefix)
	if err != nil {
		return plan, false, err
	}
	for index, anchor := range anchors {
		value, e := recipes.EconomicResult(anchor, resolved)
		if e != nil {
			return plan, false, e
		}
		inputs[index] = value.String()
		derivedInputs[index] = value.String()
	}
	plan.Results = recipes.ResultsWitness(resolved)
	for i := range strategy.Providers {
		if !ready[i] {
			if err = resolve(i, resolved); err != nil {
				return plan, false, err
			}
		}
	}
	if plan.Results == nil {
		plan.Results = map[uint]string{}
	}
	for _, outputs := range plan.Outputs {
		for _, output := range outputs {
			for index, value := range output.Results {
				if old, ok := plan.Results[index]; ok && old != value {
					return plan, false, errors.New("provider prefix witness conflicts with recipe result")
				}
				plan.Results[index] = value
			}
		}
	}
	plan.Calldata, plan.Leaves, err = assembleOutputs(recipe, tree, derivedInputs, plan.Outputs)
	if err != nil {
		return plan, false, errors.Errorf("assemble runtime: %w", err)
	}
	if err := ValidatePlanComposition(plan.Calldata, strategy.Providers, plan.Outputs); err != nil {
		return plan, false, err
	}
	if selfContained && len(plan.Results) == 0 {
		for _, group := range plan.Outputs {
			for _, out := range group {
				if len(out.Results)+len(out.Inputs)+len(out.Actions)+len(out.SkipSteps) != 0 || out.Task != nil || out.CompactBefore != 0 {
					selfContained = false
				}
			}
		}
	}
	return plan, selfContained && len(plan.Results) == 0, nil
}

// errPermissionSource marks a failure that says nothing about the executor itself.
var errPermissionSource = errors.New("permission source failed")

func (p *Planner) permissionTree(ctx context.Context, path string, snapshot recipes.Snapshot) (*recipes.Tree, error) {
	if p.PermissionSource == nil {
		return recipes.LoadTree(path)
	}
	if p.ChainID == nil || p.ChainID.Sign() <= 0 {
		return nil, errors.New("permission source requires chain ID")
	}
	raw, err := p.PermissionSource.PermissionTree(ctx, new(big.Int).Set(p.ChainID), snapshot)
	if err != nil {
		return nil, errors.Errorf("%w: %w", errPermissionSource, err)
	}
	return recipes.DecodeTree(raw)
}

func merge(inputs map[uint]string, actions map[string]hexutil.Bytes, skips *[]uint, out provider.Output) error {
	for index, value := range out.Inputs {
		if index > recipes.MaxInputIndex {
			return errors.New("input index exceeds limit")
		}
		if _, ok := inputs[index]; ok {
			return errors.Errorf("conflicting providers for input %d", index)
		}
		inputs[index] = value
	}
	for key, value := range out.Actions {
		if _, ok := actions[key]; ok {
			return errors.Errorf("conflicting providers for action %s", key)
		}
		actions[key] = value
	}
	for _, step := range out.SkipSteps {
		for _, old := range *skips {
			if old == step {
				return errors.New("duplicate skipped step")
			}
		}
		*skips = append(*skips, step)
	}
	return nil
}

func assembleOutputs(recipe recipes.Recipe, tree *recipes.Tree, derived map[uint]string, outputs [][]provider.Output) ([]byte, []common.Hash, error) {
	count := 1
	for _, group := range outputs {
		count = max(count, len(group))
	}
	var calls [][]byte
	var leaves []common.Hash
	seen := map[common.Hash]bool{}
	for i := 0; i < count; i++ {
		inputs, actions := map[uint]string{}, map[string]hexutil.Bytes{}
		maps.Copy(inputs, derived)
		var skips []uint
		for _, group := range outputs {
			out, err := executionOutput(group, i, count)
			if err != nil {
				return nil, nil, err
			}
			if err := merge(inputs, actions, &skips, out); err != nil {
				return nil, nil, err
			}
		}
		call, used, err := recipes.Assemble(recipe, tree, inputs, actions, skips)
		if err != nil {
			return nil, nil, err
		}
		calls = append(calls, call)
		for _, leaf := range used {
			if !seen[leaf] {
				seen[leaf] = true
				leaves = append(leaves, leaf)
			}
		}
	}
	if len(calls) == 1 {
		return calls[0], leaves, nil
	}
	data, err := recipes.Multicall(calls)
	return data, leaves, err
}

func executionOutput(group []provider.Output, index, count int) (provider.Output, error) {
	if len(group) == count {
		return group[index], nil
	}
	if len(group) == 1 {
		out := group[0]
		if len(out.Inputs)+len(out.Actions)+len(out.Results)+len(out.SkipSteps) == 0 && out.CompactBefore == 0 {
			return out, nil
		}
	}
	return provider.Output{}, errors.New("provider must supply runtime data for each batch execution")
}

func (p *Planner) ConfirmedSnapshot(ctx context.Context, original provider.Snapshot) (provider.Snapshot, error) {
	witness, err := p.Chain.HeaderByNumber(ctx, nil)
	if err != nil {
		return original, errors.Errorf("read confirmation head: %w", err)
	}
	if err := protocolio.CheckHeader(witness, nil); err != nil {
		return original, err
	}
	number := new(big.Int).Sub(witness.Number, new(big.Int).SetUint64(p.Confirmations))
	if number.Sign() < 0 {
		return original, errors.New("insufficient blocks for confirmations")
	}
	// No stable re-read of the live head: VerifyConfirmedSnapshot repeats it before progress is committed.
	header, err := protocolio.Ancestor(ctx, p.Chain, witness, number)
	if err != nil {
		return original, err
	}
	original.BlockNumber = new(big.Int).Set(header.Number)
	original.BlockHash = header.Hash()
	original.Timestamp = header.Time
	if original.Execution != nil {
		if err := protocolio.Execution(original); err != nil {
			return original, err
		}
	}
	return original, nil
}

// VerifyConfirmedSnapshot checks provider reads still refer to a canonical block
// with the configured number of descendants before their progress is committed.
func (p *Planner) VerifyConfirmedSnapshot(ctx context.Context, snapshot provider.Snapshot) error {
	if snapshot.BlockNumber == nil || snapshot.BlockNumber.Sign() < 0 || snapshot.BlockHash == (common.Hash{}) {
		return errors.New("invalid confirmed snapshot")
	}
	witnessNumber := new(big.Int).Add(snapshot.BlockNumber, new(big.Int).SetUint64(p.Confirmations))
	witness, err := p.Chain.HeaderByNumber(ctx, witnessNumber)
	if err != nil {
		return errors.Errorf("read snapshot confirmation block: %w", err)
	}
	if err := protocolio.CheckHeader(witness, witnessNumber); err != nil {
		return err
	}
	header, err := p.confirmedAncestor(ctx, witness, snapshot.BlockNumber)
	if err != nil {
		return err
	}
	if header.Hash() != snapshot.BlockHash || header.Time != snapshot.Timestamp {
		return errors.New("confirmed snapshot was reorganized")
	}
	if snapshot.Execution == nil {
		return nil
	}
	if err := protocolio.Execution(snapshot); err != nil {
		return err
	}
	// The authorizing receipt must still be canonical before its task can be marked done.
	executed, err := p.Chain.HeaderByNumber(ctx, snapshot.Execution.BlockNumber)
	if err != nil || protocolio.CheckHeader(executed, snapshot.Execution.BlockNumber) != nil || executed.Hash() != snapshot.Execution.BlockHash {
		return errors.New("execution receipt block is no longer canonical")
	}
	return nil
}

func (p *Planner) confirmedAncestor(ctx context.Context, witness *types.Header, number *big.Int) (*types.Header, error) {
	ancestor, err := protocolio.Ancestor(ctx, p.Chain, witness, number)
	if err != nil {
		return nil, err
	}
	stable, err := p.Chain.HeaderByNumber(ctx, witness.Number)
	if err != nil {
		return nil, errors.Errorf("recheck canonical confirmation block: %w", err)
	}
	if err := protocolio.CheckHeader(stable, witness.Number); err != nil {
		return nil, err
	}
	if stable.Hash() != witness.Hash() {
		return nil, errors.New("confirmation block was reorganized")
	}
	return ancestor, nil
}
