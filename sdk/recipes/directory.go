package recipes

import (
	"context"
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/strategydirectory"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

// FoundState says whether the host should run an executor.
type FoundState string

const (
	Runs    FoundState = "runs"
	Off     FoundState = "off"     // Nobody may start it.
	Refused FoundState = "refused" // Something is missing; Reason says what.
	Foreign FoundState = "foreign" // Somebody else starts it.
)

// Reasons of a refused executor. A fixed list: hosts may publish them.
const (
	ReasonStrategy  = "strategy"  // The protocol didn't approve the strategy.
	ReasonProgram   = "program"   // It has no steps, or steps that aren't valid.
	ReasonUnread    = "unread"    // The node didn't answer with its steps.
	ReasonGrants    = "grants"    // The account hasn't let it make each of its calls.
	ReasonApproval  = "approval"  // One of its calls isn't in the accepted list.
	ReasonAdmission = "admission" // Its AccessManager has no role for it yet.
)

// Found is one executor and whether the configured sender may run it.
type Found struct {
	Target, Account, Caller common.Address
	State                   FoundState
	Reason                  string
}

// DirectoryConfig names the contracts that executors are found through. With a
// zero Executors address only the Listed ones are read.
type DirectoryConfig struct {
	Executors common.Address // Factory of the executors.
	Adapters  common.Address // Factory of the strategies.
	Registry  common.Address // Of the strategies that the protocol approved.
	Listed    []common.Address
	Sender    common.Address
	// Confirmations is how many blocks old a contract is before it counts: what
	// the factories made is remembered, and a newer block can still be replaced.
	Confirmations uint64
	// Trees returns the calls accepted for an account. Optional: without it, or
	// when it fails, a missing call only shows when the executor is prepared.
	Trees func(context.Context, Snapshot) (*Tree, error)
}

type knownExecutor struct {
	account common.Address
	hash    common.Hash
	block   uint64
	// leaves is nil until the steps were read, and empty when they need none.
	leaves   []common.Hash
	readable bool
}

type knownStrategy struct{ adapter, vault, account common.Address }

type acceptedCalls struct {
	root   common.Hash
	leaves map[common.Hash]bool
}

// Directory finds executors on the chain. It remembers what can't change, and
// reads an executor's steps again only after they changed. Use one goroutine.
type Directory struct {
	config     DirectoryConfig
	made       []common.Address
	executors  map[common.Address]*knownExecutor
	strategies []knownStrategy
	accepted   map[common.Address]acceptedCalls
}

func NewDirectory(config DirectoryConfig) *Directory {
	return &Directory{config: config, executors: map[common.Address]*knownExecutor{}, accepted: map[common.Address]acceptedCalls{}}
}

// directoryRead collects the readings of one stage at one block.
type directoryRead struct {
	ctx      context.Context
	reader   Reader
	block    *big.Int
	requests []protocolio.ReadRequest
	results  *protocolio.ReadResults
}

func (d *directoryRead) add(target common.Address, data []byte) {
	d.requests = append(d.requests, protocolio.ContractRead(target, data, d.block, true))
}

func (d *directoryRead) load() (err error) {
	d.results, err = protocolio.ReadGroup(d.ctx, d.reader, d.requests...)
	return err
}

// Discover reads every executor at one block. An error leaves what is known as it
// was, so that the host can go on with its last list. Listed executors come first.
//
// Anybody can make an executor and name any account or caller in it. Contracts
// that only such an executor names are never called together with others: one that
// burns its gas would spoil the whole group.
func (d *Directory) Discover(ctx context.Context, reader Reader) ([]Found, error) {
	header, err := reader.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, errors.New("pin executor discovery failed")
	}
	if err = protocolio.CheckHeader(header, nil); err != nil {
		return nil, err
	}
	approved, err := d.approvedAccounts(ctx, reader, header)
	if err != nil {
		return nil, err
	}
	targets, listed, err := d.targets(ctx, reader, header)
	if err != nil {
		return nil, err
	}
	found := make([]Found, len(targets))
	var candidates []int
	for i, target := range targets {
		account := d.executors[target].account
		found[i] = Found{Target: target, Account: account, State: Refused, Reason: ReasonStrategy}
		if listed[target] || approved[account] {
			candidates = append(candidates, i)
		}
	}
	candidates, roots, err := d.identify(ctx, reader, header, found, candidates)
	if err != nil {
		return nil, err
	}
	d.readSteps(ctx, reader, found, candidates)
	if candidates, err = d.letIn(ctx, reader, header, found, candidates, listed); err != nil {
		return nil, err
	}
	candidates = d.stillAccepted(ctx, header, found, candidates, roots)
	return found, d.admitted(ctx, reader, header, found, candidates)
}

func (d *Directory) entities(ctx context.Context, reader Reader, header *types.Header, factory common.Address, known int) ([]common.Address, error) {
	settled := new(big.Int).Sub(header.Number, new(big.Int).SetUint64(d.config.Confirmations))
	if settled.Sign() <= 0 {
		return nil, nil
	}
	directory := strategydirectory.NewStrategyDirectory()
	raw, err := reader.CallContract(ctx, protocolio.ContractRead(factory, directory.PackTotalEntities(), nil, true).Call, settled)
	if err != nil {
		return nil, protocolio.Failure("count factory entities", err)
	}
	total, err := directory.UnpackTotalEntities(raw)
	if err != nil || !total.IsInt64() {
		return nil, errors.New("invalid number of factory entities")
	}
	stage := directoryRead{ctx: ctx, reader: reader, block: settled}
	for i := int64(known); i < total.Int64(); i++ {
		stage.add(factory, directory.PackEntity(big.NewInt(i)))
	}
	if err = stage.load(); err != nil {
		return nil, err
	}
	added := make([]common.Address, len(stage.requests))
	for i := range added {
		if added[i], err = unpackRead(stage.results.At(i), directory.UnpackEntity); err != nil {
			return nil, errors.Errorf("read factory entity: %w", err)
		}
	}
	return added, nil
}

// approvedAccounts starts from the strategies, never from an executor's account.
func (d *Directory) approvedAccounts(ctx context.Context, reader Reader, header *types.Header) (map[common.Address]bool, error) {
	if d.config.Executors == (common.Address{}) {
		return nil, nil
	}
	added, err := d.entities(ctx, reader, header, d.config.Adapters, len(d.strategies))
	if err != nil {
		return nil, err
	}
	directory := strategydirectory.NewStrategyDirectory()
	stage := directoryRead{ctx: ctx, reader: reader, block: header.Number}
	for _, adapter := range added {
		stage.add(adapter, directory.PackVault())
		stage.add(adapter, directory.PackAccount())
	}
	if err = stage.load(); err != nil {
		return nil, err
	}
	strategies := d.strategies
	for i, adapter := range added {
		one := knownStrategy{adapter: adapter}
		if one.vault, err = unpackRead(stage.results.At(2*i), directory.UnpackVault); err != nil {
			return nil, errors.Errorf("read strategy vault: %w", err)
		}
		if one.account, err = unpackRead(stage.results.At(2*i+1), directory.UnpackAccount); err != nil {
			return nil, errors.Errorf("read strategy account: %w", err)
		}
		strategies = append(strategies, one)
	}
	d.strategies = strategies
	stage = directoryRead{ctx: ctx, reader: reader, block: header.Number}
	for _, one := range strategies {
		stage.add(d.config.Registry, directory.PackIsWhitelisted(one.vault, one.adapter))
	}
	if err = stage.load(); err != nil {
		return nil, err
	}
	approved := make(map[common.Address]bool, len(strategies))
	for i, one := range strategies {
		if approved[one.account], err = unpackRead(stage.results.At(i), directory.UnpackIsWhitelisted); err != nil {
			return nil, errors.Errorf("read strategy approval: %w", err)
		}
	}
	return approved, nil
}

// targets are the listed executors and those of the factory, with their accounts.
func (d *Directory) targets(ctx context.Context, reader Reader, header *types.Header) ([]common.Address, map[common.Address]bool, error) {
	var added []common.Address
	var err error
	if d.config.Executors != (common.Address{}) {
		if added, err = d.entities(ctx, reader, header, d.config.Executors, len(d.made)); err != nil {
			return nil, nil, err
		}
	}
	made := append(d.made[:len(d.made):len(d.made)], added...)
	listed := make(map[common.Address]bool, len(d.config.Listed))
	var targets, unknown []common.Address
	for _, target := range d.config.Listed {
		if !listed[target] {
			listed[target] = true
			targets = append(targets, target)
		}
	}
	for _, target := range made {
		if !listed[target] {
			targets = append(targets, target)
		}
	}
	stage := directoryRead{ctx: ctx, reader: reader, block: header.Number}
	for _, target := range targets {
		if d.executors[target] == nil {
			unknown = append(unknown, target)
			stage.add(target, executorABI.PackAccount())
		}
	}
	if err = stage.load(); err != nil {
		return nil, nil, err
	}
	for i, target := range unknown {
		account, err := unpackRead(stage.results.At(i), executorABI.UnpackAccount)
		if err != nil || account == (common.Address{}) && listed[target] {
			return nil, nil, errors.Errorf("executor %s has no readable account", target)
		}
		d.executors[target] = &knownExecutor{account: account}
	}
	d.made = made
	return targets, listed, nil
}

// identify reads who starts each candidate and which steps it has. It keeps those
// that somebody may start, and returns the accepted list of each account.
func (d *Directory) identify(ctx context.Context, reader Reader, header *types.Header, found []Found, candidates []int) ([]int, map[common.Address]common.Hash, error) {
	stage := directoryRead{ctx: ctx, reader: reader, block: header.Number}
	roots := map[common.Address]common.Hash{}
	var accounts []common.Address
	for _, i := range candidates {
		stage.add(found[i].Target, executorABI.PackCaller())
		stage.add(found[i].Target, executorABI.PackRecipeHash())
		stage.add(found[i].Target, executorABI.PackRecipeBlock())
		if _, seen := roots[found[i].Account]; !seen {
			roots[found[i].Account] = common.Hash{}
			accounts = append(accounts, found[i].Account)
		}
	}
	for _, account := range accounts {
		stage.add(account, accountABI.PackRoot())
	}
	if err := stage.load(); err != nil {
		return nil, nil, err
	}
	for i, account := range accounts {
		root, err := unpackRead(stage.results.At(3*len(candidates)+i), accountABI.UnpackRoot)
		if err != nil {
			return nil, nil, errors.Errorf("read account root: %w", err)
		}
		roots[account] = root
	}
	var started []int
	for n, i := range candidates {
		caller, err := unpackRead(stage.results.At(3*n), executorABI.UnpackCaller)
		if err != nil {
			return nil, nil, errors.Errorf("read executor caller: %w", err)
		}
		hash, err := unpackRead(stage.results.At(3*n+1), executorABI.UnpackRecipeHash)
		if err != nil {
			return nil, nil, errors.Errorf("read recipe hash: %w", err)
		}
		block, err := unpackRead(stage.results.At(3*n+2), executorABI.UnpackRecipeBlock)
		if err != nil || !block.IsUint64() {
			return nil, nil, errors.New("read recipe block")
		}
		known := d.executors[found[i].Target]
		if known.hash != hash || known.block != block.Uint64() {
			*known = knownExecutor{account: known.account, hash: hash, block: block.Uint64()}
		}
		found[i].Caller = caller
		if caller == (common.Address{}) {
			found[i].State, found[i].Reason = Off, ""
			continue
		}
		found[i].Reason = ReasonProgram
		if hash != (common.Hash{}) {
			started = append(started, i)
		}
	}
	return started, roots, nil
}

// readSteps asks for each executor's steps in a request of its own. One that
// couldn't be read is asked for again.
func (d *Directory) readSteps(ctx context.Context, reader Reader, found []Found, candidates []int) {
	var requests []protocolio.ReadRequest
	var missing []common.Address
	for _, i := range candidates {
		known := d.executors[found[i].Target]
		if known.leaves != nil {
			continue
		}
		block := new(big.Int).SetUint64(known.block)
		requests = append(requests, protocolio.ReadRequest{Kind: protocolio.ReadLogs, Filter: ethereum.FilterQuery{
			FromBlock: block, ToBlock: block, Addresses: []common.Address{found[i].Target},
			Topics: [][]common.Hash{{executorABI.GetABI().Events["SetRecipe"].ID}},
		}})
		missing = append(missing, found[i].Target)
	}
	for i, read := range readApart(ctx, reader, requests) {
		known := d.executors[missing[i]]
		// A node without old blocks may answer with nothing instead of an error.
		if read.Err != nil || len(read.Logs) == 0 {
			continue
		}
		known.leaves = []common.Hash{}
		recipe, err := recipeFromLogs(Snapshot{Executor: missing[i], RecipeBlock: known.block, RecipeHash: known.hash}, read.Logs)
		if err != nil {
			continue
		}
		inspection, err := Inspect(recipe)
		if err != nil {
			continue
		}
		known.readable = true
		seen := map[common.Hash]bool{}
		for _, slot := range inspection.Slots {
			for _, leaf := range slot.Leaves {
				if !seen[leaf] {
					seen[leaf] = true
					known.leaves = append(known.leaves, leaf)
				}
			}
		}
	}
}

// readApart reads all of them. Requests travel together, and strangers' huge
// programs can make that one answer too large: then it asks for half of them at a
// time, down to each alone.
func readApart(ctx context.Context, reader Reader, requests []protocolio.ReadRequest) []protocolio.ReadResult {
	results := make([]protocolio.ReadResult, 0, len(requests))
	group, err := protocolio.ReadGroup(ctx, reader, requests...)
	if err == nil {
		for i := range requests {
			results = append(results, group.At(i))
		}
		return results
	}
	if len(requests) == 1 || ctx.Err() != nil {
		for range requests {
			results = append(results, protocolio.ReadResult{Err: err})
		}
		return results
	}
	half := len(requests) / 2
	return append(readApart(ctx, reader, requests[:half]), readApart(ctx, reader, requests[half:])...)
}

// letIn keeps the executors whose account lets them make each of their calls. The
// first call decides whether the others are worth reading. One that needs no call
// at all was let in by nobody.
func (d *Directory) letIn(ctx context.Context, reader Reader, header *types.Header, found []Found, candidates []int, listed map[common.Address]bool) ([]int, error) {
	var kept []int
	for _, i := range candidates {
		known := d.executors[found[i].Target]
		if known.leaves == nil {
			found[i].Reason = ReasonUnread
		}
		if !known.readable {
			continue
		}
		found[i].Reason = ReasonGrants
		if len(known.leaves) > 0 || listed[found[i].Target] {
			kept = append(kept, i)
		}
	}
	for _, rest := range []bool{false, true} {
		stage := directoryRead{ctx: ctx, reader: reader, block: header.Number}
		part := func(i int) []common.Hash {
			leaves := d.executors[found[i].Target].leaves
			first := min(1, len(leaves))
			if rest {
				return leaves[first:]
			}
			return leaves[:first]
		}
		for _, i := range kept {
			for _, leaf := range part(i) {
				stage.add(found[i].Account, accountABI.PackHasRole(leaf, found[i].Target))
			}
		}
		if err := stage.load(); err != nil {
			return nil, err
		}
		read := 0
		var granted []int
		for _, i := range kept {
			all := true
			for range part(i) {
				has, err := unpackRead(stage.results.At(read), accountABI.UnpackHasRole)
				if err != nil {
					return nil, errors.Errorf("read leaf role: %w", err)
				}
				all = all && has
				read++
			}
			if all {
				granted = append(granted, i)
			}
		}
		kept = granted
	}
	return kept, nil
}

func (d *Directory) stillAccepted(ctx context.Context, header *types.Header, found []Found, candidates []int, roots map[common.Address]common.Hash) []int {
	if d.config.Trees == nil {
		return candidates
	}
	failed := map[common.Address]bool{}
	var kept []int
	for _, i := range candidates {
		account := found[i].Account
		calls, ok := d.accepted[account]
		if (!ok || calls.root != roots[account]) && !failed[account] {
			tree, err := d.config.Trees(ctx, Snapshot{Account: account, Root: roots[account], BlockNumber: header.Number.Uint64(), BlockHash: header.Hash()})
			if ok = err == nil; ok {
				calls = acceptedCalls{root: roots[account], leaves: make(map[common.Hash]bool, len(tree.Leaves))}
				for _, leaf := range tree.Leaves {
					calls.leaves[leaf.Hash] = true
				}
				d.accepted[account] = calls
			} else {
				failed[account] = true
			}
		}
		if ok && !failed[account] {
			missing := false
			for _, leaf := range d.executors[found[i].Target].leaves {
				missing = missing || !calls.leaves[leaf]
			}
			if missing {
				found[i].Reason = ReasonApproval
				continue
			}
		}
		kept = append(kept, i)
	}
	return kept
}

// admitted decides who starts the remaining ones. Their caller is a contract that
// the strategy's admin let in, but it still is read alone.
func (d *Directory) admitted(ctx context.Context, reader Reader, header *types.Header, found []Found, candidates []int) error {
	const gas = 1_000_000
	manager := accessmanager.NewAccessManager()
	selector := [4]byte(executorABI.GetABI().Methods["execute"].ID)
	var forwarded []int
	var requests []protocolio.ReadRequest
	for _, i := range candidates {
		if found[i].Caller == d.config.Sender {
			found[i].State, found[i].Reason = Runs, ""
			continue
		}
		forwarded = append(forwarded, i)
		for _, data := range [][]byte{manager.PackCanCall(d.config.Sender, found[i].Target, selector), manager.PackGetTargetFunctionRole(found[i].Target, selector)} {
			request := protocolio.ContractRead(found[i].Caller, data, header.Number, false)
			request.Call.Gas = gas
			requests = append(requests, request)
		}
	}
	reads, err := protocolio.ReadGroup(ctx, reader, requests...)
	if err != nil {
		return err
	}
	for n, i := range forwarded {
		permission, permissionErr := unpackRead(reads.At(2*n), manager.UnpackCanCall)
		role, roleErr := unpackRead(reads.At(2*n+1), manager.UnpackGetTargetFunctionRole)
		switch {
		case permissionErr == nil && permission.Immediate && permission.Delay == 0:
			found[i].State, found[i].Reason = Runs, ""
		case permissionErr == nil && roleErr == nil && role == 0:
			found[i].Reason = ReasonAdmission
		default:
			found[i].State, found[i].Reason = Foreign, ""
		}
	}
	return nil
}

func unpackRead[T any](read protocolio.ReadResult, unpack func([]byte) (T, error)) (T, error) {
	if read.Err != nil {
		var zero T
		return zero, read.Err
	}
	return unpack(read.Data)
}
