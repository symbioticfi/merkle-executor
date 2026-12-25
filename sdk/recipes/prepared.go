package recipes

import (
	"bytes"
	"context"
	"math/big"
	"strconv"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

// PreparationOptions configures authenticated recipe discovery and its RAM cache.
type PreparationOptions struct {
	ChainID *big.Int
	Cache   *RecipeCache
}

// PreparedRecipe is provisional authenticated discovery. Providers may inspect a
// copy of Recipe; prepared-batch admission authenticates assembled execution bytes.
type PreparedRecipe struct {
	Snapshot Snapshot
	Recipe   Recipe
	pending  *recipeEvidence
	cache    *RecipeCache
}

// MemberError identifies runtime data that must be deferred without discarding
// other independent candidates. Contract and gas rejection concern the envelope.
type MemberError struct {
	Index int
	// Indices contains every inactive member after a successful envelope.
	// Index remains the first member for callers handling one error at a time.
	Indices []int
	Err     error
}

func (e *MemberError) Error() string {
	return "execution member " + strconv.Itoa(e.Index) + ": " + e.Err.Error()
}
func (e *MemberError) Unwrap() error { return e.Err }

// DiscoveryResult keeps one candidate's authenticated evidence or local failure.
// An error-free result still requires prepared-batch admission before execution.
type DiscoveryResult struct {
	Prepared PreparedRecipe
	Err      error
}

// DiscoverBatch requires every configured member to authenticate successfully.
// Startup callers retain strict behavior while sharing the partial discovery core.
func DiscoverBatch(ctx context.Context, reader Reader, executors, accounts []common.Address, caller common.Address, options PreparationOptions) ([]PreparedRecipe, error) {
	results, err := DiscoverCandidates(ctx, reader, executors, accounts, caller, options)
	if err != nil {
		return nil, err
	}
	prepared := make([]PreparedRecipe, len(results))
	for i, result := range results {
		if result.Err != nil {
			return nil, &MemberError{Index: i, Err: result.Err}
		}
		prepared[i] = result.Prepared
	}
	return prepared, nil
}

// DiscoverCandidates pins all candidates to one head and batches metadata,
// shared roots and event evidence. A local member failure preserves independent
// results; transport failures fail the group. Admission rereads everything at
// a fresh head, so discovery needs no closing block guard.
func DiscoverCandidates(ctx context.Context, reader Reader, executors, accounts []common.Address, caller common.Address, options PreparationOptions) ([]DiscoveryResult, error) {
	if len(executors) == 0 || len(executors) != len(accounts) || caller == (common.Address{}) {
		return nil, errors.New("executor batch requires matching identities and caller")
	}
	if options.Cache != nil && (options.ChainID == nil || options.ChainID.Sign() <= 0) {
		return nil, errors.New("recipe cache requires a positive chain ID")
	}
	snapshots := make([]Snapshot, len(executors))
	seen := map[common.Address]bool{}
	for i, executor := range executors {
		if executor == (common.Address{}) || accounts[i] == (common.Address{}) || seen[executor] {
			return nil, errors.New("invalid or duplicate batch executor identity")
		}
		seen[executor] = true
		snapshots[i] = Snapshot{Executor: executor, Account: accounts[i]}
	}
	header, err := reader.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, errors.Errorf("pin recipe batch: %w", err)
	}
	if err = protocolio.CheckHeader(header, nil); err != nil {
		return nil, err
	}
	requests, indices := batchSnapshotRequests(snapshots, header.Number)
	reads, err := protocolio.ReadGroup(ctx, reader, requests...)
	if err != nil {
		return nil, err
	}
	results := make([]DiscoveryResult, len(snapshots))
	// Block number and event topic are identical within each filter. Bound the
	// address list as well as the number of requests sent by ReadGroup.
	groupForBlock := make(map[uint64]int)
	var eventReads []protocolio.ReadRequest
	var eventMembers []map[common.Address]*DiscoveryResult
	for i, snapshot := range snapshots {
		snapshot, err = decodeBatchSnapshot(snapshot, header, reads, indices[i])
		if err == nil && snapshot.Caller == (common.Address{}) {
			err = errors.Errorf("%w: the executor is switched off", provider.ErrNotReady)
		}
		if err == nil && snapshot.Caller != caller {
			err = errors.New("batch executor caller mismatch")
		}
		if err == nil {
			err = validateRecipeMetadata(snapshot)
		}
		if err != nil {
			results[i].Err = err
			continue
		}
		results[i].Prepared = PreparedRecipe{Snapshot: snapshot, cache: options.Cache}
		if recipe, ok := options.Cache.authenticated(snapshot, options.ChainID); ok {
			setPreparedRecipe(&results[i].Prepared, recipe, options.ChainID)
			continue
		}
		group, exists := groupForBlock[snapshot.RecipeBlock]
		if !exists || len(eventMembers[group]) == protocolio.MaxReadBatch {
			group = len(eventReads)
			groupForBlock[snapshot.RecipeBlock] = group
			block := new(big.Int).SetUint64(snapshot.RecipeBlock)
			filter := ethereum.FilterQuery{FromBlock: block, ToBlock: block, Topics: [][]common.Hash{{executorABI.GetABI().Events["SetRecipe"].ID}}}
			eventReads = append(eventReads, protocolio.ReadRequest{Kind: protocolio.ReadLogs, Filter: filter})
			eventMembers = append(eventMembers, make(map[common.Address]*DiscoveryResult))
		}
		eventReads[group].Filter.Addresses = append(eventReads[group].Filter.Addresses, snapshot.Executor)
		eventMembers[group][snapshot.Executor] = &results[i]
	}
	evidence, err := protocolio.ReadGroup(ctx, reader, eventReads...)
	if err != nil {
		return nil, err
	}
	for i, members := range eventMembers {
		applyRecipeEvents(members, evidence.At(i), options.ChainID)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func setPreparedRecipe(prepared *PreparedRecipe, recipe Recipe, chainID *big.Int) {
	prepared.Recipe = recipe
	if prepared.cache != nil {
		pending := &recipeEvidence{key: evidenceKey{chainID: chainID.String(), executor: prepared.Snapshot.Executor}, recipe: CloneRecipe(recipe), hash: prepared.Snapshot.RecipeHash, block: prepared.Snapshot.RecipeBlock}
		if prepared.cache.retainable(pending) {
			prepared.pending = pending
		}
	}
}

// A missing or malformed event belongs to its executor. A failed filter or a
// response outside its address list cannot supply evidence for that filter.
func applyRecipeEvents(members map[common.Address]*DiscoveryResult, read protocolio.ReadResult, chainID *big.Int) {
	logs := make(map[common.Address][]types.Log, len(members))
	if read.Err == nil {
		for _, event := range read.Logs {
			if members[event.Address] == nil {
				read.Err = errors.New("SetRecipe log outside requested executors")
				break
			}
			logs[event.Address] = append(logs[event.Address], event)
		}
	}
	for executor, member := range members {
		if read.Err != nil {
			member.Err = errors.Errorf("read recipe events: %w", read.Err)
			continue
		}
		recipe, err := recipeFromLogs(member.Prepared.Snapshot, logs[executor])
		if err != nil {
			member.Err = err
			continue
		}
		setPreparedRecipe(&member.Prepared, recipe, chainID)
	}
}

func batchSnapshotRequests(snapshots []Snapshot, block *big.Int) ([]protocolio.ReadRequest, [][5]int) {
	var requests []protocolio.ReadRequest
	indices := make([][5]int, len(snapshots))
	roots := map[common.Address]int{}
	for i, snapshot := range snapshots {
		for j, request := range snapshotRequests(snapshot.Executor, block) {
			indices[i][j] = len(requests)
			requests = append(requests, request)
		}
		index, exists := roots[snapshot.Account]
		if !exists {
			index = len(requests)
			roots[snapshot.Account] = index
			requests = append(requests, protocolio.ContractRead(snapshot.Account, accountABI.PackRoot(), block, true))
		}
		indices[i][4] = index
	}
	return requests, indices
}

func decodeBatchSnapshot(snapshot Snapshot, header *types.Header, reads *protocolio.ReadResults, indices [5]int) (Snapshot, error) {
	current, err := decodeExecutorSnapshot(snapshot.Executor, snapshot.Account, header, func(j int) ([]byte, error) { result := reads.At(indices[j]); return result.Data, result.Err })
	if err != nil {
		return Snapshot{}, err
	}
	root := reads.At(indices[4])
	return decodeSnapshotRoot(current, root.Data, root.Err)
}

func decodeBatchSnapshots(snapshots []Snapshot, header *types.Header, reads *protocolio.ReadResults, indices [][5]int) ([]Snapshot, error) {
	out := make([]Snapshot, len(snapshots))
	for i, snapshot := range snapshots {
		current, err := decodeBatchSnapshot(snapshot, header, reads, indices[i])
		if err != nil {
			return nil, &MemberError{Index: i, Err: err}
		}
		out[i] = current
	}
	return out, nil
}

// ValidatePreparedBatch authenticates all selected members at one fresh head
// and simulates the exact transaction there. Block hashes are not re-proven:
// the recipe is bound by its on-chain hash and the executor re-checks every
// commitment on inclusion, so a moved head costs at most a reverted send.
// Cache entries become visible only after complete admission succeeds.
// The optional maxGas budget defaults to 16,777,216 when omitted or zero and is
// bounded by the fresh block gas limit. More than one budget is invalid.
func ValidatePreparedBatch(ctx context.Context, reader Reader, prepared []PreparedRecipe, calls []ExecutorCall, leaves [][]common.Hash, witnesses []map[uint]string, caller common.Address, maxGas ...uint64) error {
	return validatePreparedBatch(ctx, reader, prepared, calls, leaves, witnesses, caller, common.Address{}, nil, true, maxGas)
}

// ValidatePreparedBatchForSender checks immediate AccessManager authorization,
// the exact outer call and the executor's results under the signing EOA at the
// same fresh block. Several executors share one atomic manager multicall.
func ValidatePreparedBatchForSender(ctx context.Context, reader Reader, prepared []PreparedRecipe, calls []ExecutorCall, leaves [][]common.Hash, witnesses []map[uint]string, caller, sender common.Address, maxGas ...uint64) error {
	return validatePreparedBatch(ctx, reader, prepared, calls, leaves, witnesses, caller, sender, nil, true, maxGas)
}

// PreparedBatchSimulationRequest contains independent copies of authenticated
// calls and their fresh execution context. Mutating it cannot change admission.
type PreparedBatchSimulationRequest struct {
	Calls       []ExecutorCall
	Caller      common.Address
	BlockNumber *big.Int
	GasLimit    uint64
}

// PreparedBatchSimulation must simulate the exact selected calls inside the
// unchanged external envelope at the supplied block and gas limit. The host owns
// external usefulness and settlement semantics; no inner return bytes are needed.
type PreparedBatchSimulation func(context.Context, PreparedBatchSimulationRequest) error

// ValidatePreparedBatchWithSimulation shares recipe, identity and role guards
// with ValidatePreparedBatch. Its mandatory callback validates an external
// envelope instead of generic result witnesses and HasWork classification.
// The optional maxGas budget has the same defaults and bounds as that entry point.
func ValidatePreparedBatchWithSimulation(ctx context.Context, reader Reader, prepared []PreparedRecipe, calls []ExecutorCall, leaves [][]common.Hash, caller common.Address, simulate PreparedBatchSimulation, maxGas ...uint64) error {
	if simulate == nil {
		return errors.New("external prepared batch simulation required")
	}
	return validatePreparedBatch(ctx, reader, prepared, calls, leaves, nil, caller, common.Address{}, simulate, true, maxGas)
}

// ValidatePreparedRoutesWithSimulation authenticates each recipe's own caller at
// the same fresh block and simulates the complete external transaction once.
// The callback receives the outer executor as Caller and must exercise every
// selected recipe, including any AccessManager forwarding.
func ValidatePreparedRoutesWithSimulation(ctx context.Context, reader Reader, prepared []PreparedRecipe, calls []ExecutorCall, leaves [][]common.Hash, executor common.Address, simulate PreparedBatchSimulation, maxGas ...uint64) error {
	if simulate == nil {
		return errors.New("external prepared batch simulation required")
	}
	return validatePreparedBatch(ctx, reader, prepared, calls, leaves, nil, executor, common.Address{}, simulate, false, maxGas)
}

func validatePreparedBatch(ctx context.Context, reader Reader, prepared []PreparedRecipe, calls []ExecutorCall, leaves [][]common.Hash, witnesses []map[uint]string, caller, sender common.Address, simulate PreparedBatchSimulation, uniformCaller bool, maxGas []uint64) error {
	if len(maxGas) > 1 {
		return errors.New("one transaction gas budget allowed")
	}
	gasLimit := params.MaxTxGas
	if len(maxGas) == 1 && maxGas[0] != 0 {
		gasLimit = maxGas[0]
	}
	if len(prepared) == 0 || len(prepared) != len(calls) || len(prepared) != len(leaves) || (simulate == nil && len(prepared) != len(witnesses)) || caller == (common.Address{}) {
		return errors.New("prepared batch member count or caller mismatch")
	}
	snapshots := make([]Snapshot, len(prepared))
	for i, member := range prepared {
		snapshot := member.Snapshot
		if snapshot.Caller == (common.Address{}) || (uniformCaller && snapshot.Caller != caller) || snapshot.Executor != calls[i].Executor || snapshot.Account == (common.Address{}) {
			return errors.New("prepared batch identity mismatch")
		}
		hash, err := HashRecipe(member.Recipe)
		if err != nil || hash != snapshot.RecipeHash {
			return errors.New("prepared recipe commitment mismatch")
		}
		entries, err := Executions(calls[i].Data)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			decoded, _ := decodeExecution(entry)
			hash, _ := HashRecipe(decoded.recipe)
			if hash != snapshot.RecipeHash {
				return errors.New("execution differs from prepared recipe")
			}
		}
		snapshots[i] = snapshot
	}
	current, err := reader.HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	if err = protocolio.CheckHeader(current, nil); err != nil {
		return err
	}
	gasLimit = min(gasLimit, current.GasLimit)
	if gasLimit == 0 {
		return errors.New("positive block gas limit required")
	}
	requests, indices := batchSnapshotRequests(snapshots, current.Number)
	roleStart := len(requests)
	type roleKey struct {
		account, executor common.Address
		leaf              common.Hash
	}
	seen := map[roleKey]bool{}
	var roles []common.Hash
	var roleOwners []int
	for i, snapshot := range snapshots {
		for _, leaf := range leaves[i] {
			key := roleKey{snapshot.Account, snapshot.Executor, leaf}
			if seen[key] {
				continue
			}
			seen[key] = true
			roles = append(roles, leaf)
			roleOwners = append(roleOwners, i)
			requests = append(requests, protocolio.ContractRead(snapshot.Account, accountABI.PackHasRole(leaf, snapshot.Executor), current.Number, true))
		}
	}
	forwarded := sender != (common.Address{}) && sender != caller
	grantStart := len(requests)
	if forwarded && len(calls) > 1 {
		manager := accessmanager.NewAccessManager()
		for _, call := range calls {
			requests = append(requests, protocolio.ContractRead(caller, manager.PackCanCall(sender, call.Executor, [4]byte(executorABI.GetABI().Methods["execute"].ID)), current.Number, true))
		}
	}
	direct := simulate == nil && !forwarded && len(calls) == 1 && !isMulticall(calls[0].Data)
	simulationIndex := len(requests)
	if direct {
		requests = append(requests, protocolio.ReadRequest{Kind: protocolio.ReadCall, Call: ethereum.CallMsg{From: caller, To: &calls[0].Executor, Data: calls[0].Data, Gas: gasLimit}, Block: current.Number})
	}
	reads, err := protocolio.ReadGroup(ctx, reader, requests...)
	if err != nil {
		return err
	}
	fresh, err := decodeBatchSnapshots(snapshots, current, reads, indices)
	if err != nil {
		return err
	}
	for i, snapshot := range snapshots {
		if fresh[i].Account != snapshot.Account || fresh[i].Caller != snapshot.Caller || fresh[i].RecipeHash != snapshot.RecipeHash || fresh[i].RecipeBlock != snapshot.RecipeBlock || fresh[i].Root != snapshot.Root {
			return &MemberError{Index: i, Err: errors.New("executor identity, caller, recipe or root changed; prepare again")}
		}
	}
	for i, leaf := range roles {
		if err = verifyRoleResults([]common.Hash{leaf}, func(int) protocolio.ReadResult { return reads.At(roleStart + i) }); err != nil {
			return &MemberError{Index: roleOwners[i], Err: err}
		}
	}
	if forwarded && len(calls) > 1 {
		for i := range calls {
			grant := reads.At(grantStart + i)
			if err = grant.Err; err == nil {
				err = requireImmediateGrant(grant.Data)
			}
			if err != nil {
				return &MemberError{Index: i, Err: err}
			}
		}
	}
	var inactive []int
	if simulate != nil {
		request := PreparedBatchSimulationRequest{Calls: make([]ExecutorCall, len(calls)), Caller: caller, BlockNumber: new(big.Int).Set(current.Number), GasLimit: gasLimit}
		for i, call := range calls {
			request.Calls[i] = ExecutorCall{Executor: call.Executor, Data: bytes.Clone(call.Data)}
		}
		if err = simulate(ctx, request); err != nil {
			return simulationFailure(ctx, err)
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	} else {
		var results [][]byte
		if len(calls) == 1 {
			pin := snapshots[0]
			pin.BlockNumber, pin.BlockHash, pin.Timestamp = current.Number.Uint64(), current.Hash(), current.Time
			if forwarded {
				pin.Sender = sender
				entries, _ := Executions(calls[0].Data)
				returned, e := simulateForwarded(ctx, reader, pin, calls[0].Data, entries, gasLimit)
				if e != nil {
					return e
				}
				result := returned[0]
				if isMulticall(calls[0].Data) {
					result, e = batchArguments.Pack(returned)
					if e != nil {
						return e
					}
				}
				results = [][]byte{result}
			} else if isMulticall(calls[0].Data) {
				backend, ok := reader.(BatchReader)
				if !ok {
					return errors.New("batch validation requires code-override support")
				}
				entries, _ := Executions(calls[0].Data)
				returned, e := SimulateBatch(ctx, backend, pin, entries, gasLimit)
				if e != nil {
					return e
				}
				raw, e := batchArguments.Pack(returned)
				if e != nil {
					return e
				}
				results = [][]byte{raw}
			} else {
				simulation := reads.At(simulationIndex)
				if simulation.Err != nil {
					return simulationFailure(ctx, simulation.Err)
				}
				results = [][]byte{simulation.Data}
			}
		} else {
			backend, ok := reader.(BatchReader)
			if !ok {
				return errors.New("executor batch requires code-override support")
			}
			if forwarded {
				results, err = simulateForwardedExecutors(ctx, backend, sender, caller, calls, current.Number, gasLimit)
			} else {
				results, err = SimulateExecutors(ctx, backend, caller, calls, current.Number, gasLimit)
			}
			if err != nil {
				return err
			}
		}
		for i, call := range calls {
			if err = VerifyResults(call.Data, results[i], witnesses[i]); err != nil {
				return &MemberError{Index: i, Err: err}
			}
			work, e := hasWork(call.Data, results[i], prepared[i].Snapshot.MinimumMove)
			if e != nil {
				return &MemberError{Index: i, Err: e}
			}
			if !work {
				inactive = append(inactive, i)
			}
		}
	}
	for _, member := range prepared {
		member.cache.put(member.pending)
	}
	if len(inactive) != 0 {
		return &MemberError{Index: inactive[0], Indices: inactive, Err: provider.ErrNotReady}
	}
	return nil
}
