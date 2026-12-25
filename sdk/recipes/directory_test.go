package recipes

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/strategydirectory"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
)

type chainExecutor struct {
	account, caller common.Address
	recipe          Recipe
	block           uint64
	granted         map[common.Hash]bool
}

type chainStrategy struct {
	adapter, vault common.Address
	approved       bool
	root           common.Hash
}

type chainManager struct {
	immediate bool
	delay     uint32
	role      uint64
}

// directoryChain answers like the deployed contracts and counts what it is asked.
type directoryChain struct {
	t          *testing.T
	head       uint64
	order      []common.Address
	executors  map[common.Address]*chainExecutor
	strategies map[common.Address]*chainStrategy
	accounts   []common.Address
	managers   map[common.Address]chainManager
	down       bool
	forgetful  bool // A node without old blocks may answer with no events.
	settled    uint64
	fresh      int            // So many of the last executors are in newer blocks than the settled one.
	huge       common.Address // An answer that holds its steps with others is refused as a whole.

	largest, reads, logs int
	grouped              map[common.Address]bool
}

var (
	factoryAddress  = common.HexToAddress("0xf1")
	adaptersAddress = common.HexToAddress("0xf2")
	registryAddress = common.HexToAddress("0xf3")
	serviceAddress  = common.HexToAddress("0x5e")
	accountAddress  = common.HexToAddress("0xacc1")
	firstLeaf       = common.HexToHash("0x11")
	secondLeaf      = common.HexToHash("0x22")
)

func newDirectoryChain(t *testing.T) *directoryChain {
	return &directoryChain{t: t, head: 100, executors: map[common.Address]*chainExecutor{}, accounts: []common.Address{accountAddress},
		strategies: map[common.Address]*chainStrategy{accountAddress: {adapter: common.HexToAddress("0xada1"), vault: common.HexToAddress("0x0a1"), approved: true, root: common.HexToHash("0x77")}},
		managers:   map[common.Address]chainManager{}, grouped: map[common.Address]bool{}}
}

func (c *directoryChain) add(target common.Address, change func(*chainExecutor)) {
	one := &chainExecutor{account: accountAddress, caller: serviceAddress, block: 50, granted: map[common.Hash]bool{firstLeaf: true, secondLeaf: true},
		recipe: Recipe{Steps: [][]byte{manageStep(c.t, firstLeaf, literal(1), nil), manageStep(c.t, secondLeaf, literal(1), nil)}}}
	if change != nil {
		change(one)
	}
	c.executors[target] = one
	c.order = append(c.order, target)
}

func (c *directoryChain) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if c.down {
		return nil, errors.New("node is down")
	}
	if number == nil {
		number = new(big.Int).SetUint64(c.head)
	}
	return &types.Header{Number: number}, nil
}

func (c *directoryChain) FilterLogs(_ context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	c.logs++
	if c.forgetful {
		return nil, nil
	}
	if len(query.Addresses) != 1 || query.FromBlock.Cmp(query.ToBlock) != 0 {
		c.t.Fatal("an executor's steps are read alone, at one block")
	}
	one := c.executors[query.Addresses[0]]
	event := executorABI.GetABI().Events["SetRecipe"]
	hash, err := HashRecipe(one.recipe)
	if err != nil {
		c.t.Fatal(err)
	}
	return []types.Log{{Address: query.Addresses[0], BlockNumber: one.block, Topics: []common.Hash{event.ID, hash}, Data: pack(c.t, event.Inputs.NonIndexed(), one.recipe.Queries, one.recipe.Steps)}}, nil
}

func (c *directoryChain) BatchRead(ctx context.Context, requests []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	c.largest = max(c.largest, len(requests))
	for _, request := range requests {
		if request.Kind == protocolio.ReadLogs && len(requests) > 1 && request.Filter.Addresses[0] == c.huge {
			return nil, errors.New("the answer is too large")
		}
	}
	results := make([]protocolio.ReadResult, len(requests))
	for i, request := range requests {
		if request.Kind == protocolio.ReadLogs {
			results[i].Logs, results[i].Err = c.FilterLogs(ctx, request.Filter)
			continue
		}
		if request.MulticallSafe {
			c.grouped[*request.Call.To] = true
		}
		results[i].Data, results[i].Err = c.CallContract(ctx, request.Call, request.Block)
	}
	return results, nil
}

func (c *directoryChain) CallContract(_ context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	c.reads++
	if block == nil || block.Uint64() != c.head && (block.Uint64() != c.settled || *call.To != factoryAddress && *call.To != adaptersAddress) {
		c.t.Fatal("a reading isn't pinned to the head")
	}
	directory := strategydirectory.NewStrategyDirectory()
	entities := map[common.Address][]common.Address{factoryAddress: c.order}
	if block.Uint64() == c.settled {
		entities[factoryAddress] = c.order[:len(c.order)-c.fresh]
	}
	for _, account := range c.accounts {
		entities[adaptersAddress] = append(entities[adaptersAddress], c.strategies[account].adapter)
	}
	to := *call.To
	if list, ok := entities[to]; ok {
		contractABI := directory.GetABI()
		method, err := contractABI.MethodById(call.Data)
		if err != nil {
			c.t.Fatal(err)
		}
		if method.Name == "totalEntities" {
			return method.Outputs.Pack(big.NewInt(int64(len(list))))
		}
		args, err := method.Inputs.Unpack(call.Data[4:])
		if err != nil {
			c.t.Fatal(err)
		}
		return method.Outputs.Pack(list[args[0].(*big.Int).Int64()])
	}
	for account, strategy := range c.strategies {
		switch {
		case to == strategy.adapter && bytes.Equal(call.Data, directory.PackAccount()):
			return directory.GetABI().Methods["account"].Outputs.Pack(account)
		case to == strategy.adapter && bytes.Equal(call.Data, directory.PackVault()):
			return directory.GetABI().Methods["vault"].Outputs.Pack(strategy.vault)
		case to == registryAddress && bytes.Equal(call.Data, directory.PackIsWhitelisted(strategy.vault, strategy.adapter)):
			return directory.GetABI().Methods["isWhitelisted"].Outputs.Pack(strategy.approved)
		case to == account && bytes.Equal(call.Data, accountABI.PackRoot()):
			return accountABI.GetABI().Methods["root"].Outputs.Pack(strategy.root)
		}
	}
	if one := c.executors[to]; one != nil {
		contractABI := executorABI.GetABI()
		method, err := contractABI.MethodById(call.Data)
		if err != nil {
			c.t.Fatal(err)
		}
		switch method.Name {
		case "account":
			return method.Outputs.Pack(one.account)
		case "caller":
			return method.Outputs.Pack(one.caller)
		case "recipeBlock":
			return method.Outputs.Pack(new(big.Int).SetUint64(one.block))
		case "recipeHash":
			hash := common.Hash{}
			if one.block != 0 {
				if hash, err = HashRecipe(one.recipe); err != nil {
					c.t.Fatal(err)
				}
			}
			return method.Outputs.Pack(hash)
		}
	}
	if manager, ok := c.managers[to]; ok {
		contractABI := accessmanager.NewAccessManager().GetABI()
		method, err := contractABI.MethodById(call.Data)
		if err != nil {
			c.t.Fatal(err)
		}
		if method.Name == "getTargetFunctionRole" {
			return method.Outputs.Pack(manager.role)
		}
		return method.Outputs.Pack(manager.immediate, manager.delay)
	}
	contractABI := accountABI.GetABI()
	if method, err := contractABI.MethodById(call.Data); err == nil && method.Name == "hasRole" {
		args, err := method.Inputs.Unpack(call.Data[4:])
		if err != nil {
			c.t.Fatal(err)
		}
		one := c.executors[args[1].(common.Address)]
		return method.Outputs.Pack(one != nil && one.account == to && one.granted[common.Hash(args[0].([32]byte))])
	}
	return nil, nil // An address without code answers with nothing.
}

func directoryOf(change func(*DirectoryConfig)) *Directory {
	config := DirectoryConfig{Executors: factoryAddress, Adapters: adaptersAddress, Registry: registryAddress, Sender: serviceAddress}
	if change != nil {
		change(&config)
	}
	return NewDirectory(config)
}

func discovered(t *testing.T, directory *Directory, chain *directoryChain) map[common.Address]Found {
	t.Helper()
	found, err := directory.Discover(t.Context(), chain)
	if err != nil {
		t.Fatal(err)
	}
	byTarget := map[common.Address]Found{}
	for _, one := range found {
		byTarget[one.Target] = one
	}
	return byTarget
}

func TestDirectoryRunsOnlyWhatMeetsEveryCondition(t *testing.T) {
	manager := common.HexToAddress("0x3a")
	target := common.HexToAddress("0xe1")
	for _, tc := range []struct {
		name   string
		change func(*directoryChain, *chainExecutor)
		state  FoundState
		reason string
	}{
		{name: "calls it itself", state: Runs},
		{name: "through a manager that lets it in", state: Runs, change: func(c *directoryChain, e *chainExecutor) {
			e.caller, c.managers[manager] = manager, chainManager{immediate: true, role: 3}
		}},
		{name: "no caller", state: Off, change: func(_ *directoryChain, e *chainExecutor) { e.caller = common.Address{} }},
		{name: "a strategy that wasn't approved", state: Refused, reason: ReasonStrategy, change: func(c *directoryChain, _ *chainExecutor) { c.strategies[accountAddress].approved = false }},
		{name: "an account that no strategy has", state: Refused, reason: ReasonStrategy, change: func(_ *directoryChain, e *chainExecutor) { e.account = common.HexToAddress("0xbad") }},
		{name: "no program", state: Refused, reason: ReasonProgram, change: func(_ *directoryChain, e *chainExecutor) { e.block = 0 }},
		{name: "a program nobody can read", state: Refused, reason: ReasonProgram, change: func(_ *directoryChain, e *chainExecutor) { e.recipe = Recipe{Steps: [][]byte{{255}}} }},
		{name: "nothing let in", state: Refused, reason: ReasonGrants, change: func(_ *directoryChain, e *chainExecutor) { clear(e.granted) }},
		{name: "one call not let in", state: Refused, reason: ReasonGrants, change: func(_ *directoryChain, e *chainExecutor) { delete(e.granted, secondLeaf) }},
		{name: "a program that needs nothing let in", state: Refused, reason: ReasonGrants, change: func(c *directoryChain, e *chainExecutor) {
			e.recipe = Recipe{Steps: [][]byte{step(Call, pack(c.t, callArgs, common.HexToAddress("0x9999"), []byte{1, 2, 3, 4}, []*big.Int{}))}}
		}},
		{name: "a manager without a role for it", state: Refused, reason: ReasonAdmission, change: func(c *directoryChain, e *chainExecutor) { e.caller, c.managers[manager] = manager, chainManager{} }},
		{name: "a manager that keeps it for another service", state: Foreign, change: func(c *directoryChain, e *chainExecutor) {
			e.caller, c.managers[manager] = manager, chainManager{role: 2}
		}},
		{name: "a manager that makes it wait", state: Foreign, change: func(c *directoryChain, e *chainExecutor) {
			e.caller, c.managers[manager] = manager, chainManager{delay: 60, role: 3}
		}},
		{name: "somebody else's wallet", state: Foreign, change: func(_ *directoryChain, e *chainExecutor) { e.caller = common.HexToAddress("0x99") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newDirectoryChain(t)
			chain.add(target, nil)
			if tc.change != nil {
				tc.change(chain, chain.executors[target])
			}
			found := discovered(t, directoryOf(nil), chain)[target]
			if found.State != tc.state || found.Reason != tc.reason || found.Account != chain.executors[target].account {
				t.Fatalf("found %+v, want %s %s", found, tc.state, tc.reason)
			}
		})
	}
}

func TestDirectoryNamesACallThatIsNoLongerAccepted(t *testing.T) {
	chain := newDirectoryChain(t)
	target := common.HexToAddress("0xe1")
	chain.add(target, nil)
	reads, fails := 0, true
	accepted := []Leaf{{Hash: firstLeaf}}
	directory := directoryOf(func(c *DirectoryConfig) {
		c.Trees = func(_ context.Context, snapshot Snapshot) (*Tree, error) {
			reads++
			if snapshot.Account != accountAddress || snapshot.Root != chain.strategies[accountAddress].root || snapshot.BlockNumber != chain.head {
				t.Fatalf("wrong list asked for: %+v", snapshot)
			}
			if fails {
				return nil, errors.New("our backend is down")
			}
			return &Tree{Root: snapshot.Root, Leaves: accepted}, nil
		}
	})
	// A list that can't be read says nothing against it.
	if found := discovered(t, directory, chain)[target]; found.State != Runs {
		t.Fatalf("found %+v", found)
	}
	fails = false
	for range 2 {
		if found := discovered(t, directory, chain)[target]; found.State != Refused || found.Reason != ReasonApproval {
			t.Fatalf("found %+v", found)
		}
	}
	if reads != 2 {
		t.Fatalf("the same list was read %d times", reads)
	}
	accepted, chain.strategies[accountAddress].root = []Leaf{{Hash: firstLeaf}, {Hash: secondLeaf}}, common.HexToHash("0x78")
	if found := discovered(t, directory, chain)[target]; found.State != Runs {
		t.Fatalf("found %+v", found)
	}
}

func TestDirectoryFollowsChanges(t *testing.T) {
	chain := newDirectoryChain(t)
	first, second := common.HexToAddress("0xe1"), common.HexToAddress("0xe2")
	chain.add(first, nil)
	directory := directoryOf(nil)
	if found := discovered(t, directory, chain); len(found) != 1 || found[first].State != Runs {
		t.Fatalf("found %+v", found)
	}
	chain.add(second, nil)
	chain.executors[first].caller = common.Address{}
	chain.head++
	if found := discovered(t, directory, chain); found[first].State != Off || found[second].State != Runs {
		t.Fatalf("found %+v", found)
	}
	// Another program needs other calls.
	third := common.HexToHash("0x33")
	chain.executors[second].recipe = Recipe{Steps: [][]byte{manageStep(t, third, literal(1), nil)}}
	chain.executors[second].block = 101
	chain.head++
	if found := discovered(t, directory, chain); found[second].Reason != ReasonGrants {
		t.Fatalf("found %+v", found)
	}
	chain.down = true
	if _, err := directory.Discover(t.Context(), chain); err == nil {
		t.Fatal("a node that is down wasn't reported")
	}
	chain.down = false
	chain.executors[second].granted[third] = true
	if found := discovered(t, directory, chain); found[second].State != Runs {
		t.Fatalf("found %+v", found)
	}
}

func TestDirectoryAsksAgainForStepsThatANodeForgot(t *testing.T) {
	chain := newDirectoryChain(t)
	target := common.HexToAddress("0xe1")
	chain.add(target, nil)
	directory := directoryOf(nil)
	chain.forgetful = true
	if one := discovered(t, directory, chain)[target]; one.State != Refused || one.Reason != ReasonUnread {
		t.Fatal(one)
	}
	chain.forgetful = false
	if one := discovered(t, directory, chain)[target]; one.State != Runs {
		t.Fatal(one)
	}
}

func TestDirectoryReadsTheOthersBesideAHugeProgram(t *testing.T) {
	chain := newDirectoryChain(t)
	chain.huge = common.HexToAddress("0x666")
	var mine []common.Address
	for i := range 9 {
		mine = append(mine, common.BigToAddress(big.NewInt(int64(0xe1+i))))
		chain.add(mine[i], nil)
	}
	chain.add(chain.huge, func(e *chainExecutor) { clear(e.granted) })
	directory := directoryOf(nil)
	found := discovered(t, directory, chain)
	for _, target := range mine {
		if found[target].State != Runs {
			t.Fatal(found[target])
		}
	}
	chain.logs = 0
	if one := discovered(t, directory, chain)[chain.huge]; one.Reason != ReasonGrants || chain.logs != 0 {
		t.Fatalf("read again: %d, %+v", chain.logs, one)
	}
}

func TestDirectoryOnlyRemembersWhatIsSettled(t *testing.T) {
	chain := newDirectoryChain(t)
	mine, gone, later := common.HexToAddress("0xe1"), common.HexToAddress("0xe2"), common.HexToAddress("0xe3")
	chain.add(mine, nil)
	chain.add(gone, nil)
	chain.settled, chain.fresh = 98, 1
	directory := directoryOf(func(c *DirectoryConfig) { c.Confirmations = 2 })
	if found := discovered(t, directory, chain); len(found) != 1 || found[mine].State != Runs {
		t.Fatal(found)
	}
	// Its block was replaced by one with another in its place.
	chain.executors[later], chain.order[1] = chain.executors[gone], later
	delete(chain.executors, gone)
	chain.fresh = 0
	if found := discovered(t, directory, chain); len(found) != 2 || found[later].State != Runs {
		t.Fatal(found)
	}
	// A chain that is younger than that has none yet.
	chain.head, chain.settled = 1, 0
	if found := discovered(t, directoryOf(func(c *DirectoryConfig) { c.Confirmations = 2 }), chain); len(found) != 0 {
		t.Fatal(found)
	}
}

func TestDirectoryKeepsStrangersCheap(t *testing.T) {
	chain := newDirectoryChain(t)
	mine := common.HexToAddress("0xe1")
	chain.add(mine, nil)
	hostile := common.HexToAddress("0x666")
	for i := range 1000 {
		chain.add(common.BigToAddress(big.NewInt(int64(0x10000+i))), func(e *chainExecutor) {
			clear(e.granted)
			if i%2 == 0 {
				e.account = hostile
			} else {
				// It names a real strategy, and a contract of its own as who starts it.
				e.caller = hostile
			}
		})
	}
	directory := directoryOf(nil)
	found := discovered(t, directory, chain)
	if len(found) != 1001 || found[mine].State != Runs {
		t.Fatalf("found %d", len(found))
	}
	if chain.largest > protocolio.MaxReadBatch {
		t.Fatalf("a group of %d", chain.largest)
	}
	if chain.logs != 501 {
		t.Fatalf("read the steps of %d", chain.logs)
	}
	if chain.grouped[hostile] {
		t.Fatal("a stranger's contract is read together with others")
	}
	chain.reads, chain.logs = 0, 0
	discovered(t, directory, chain)
	if chain.logs != 0 || chain.reads > 2100 {
		t.Fatalf("read again: %d calls, %d steps", chain.reads, chain.logs)
	}
}

func TestDirectoryWatchesListedExecutors(t *testing.T) {
	chain := newDirectoryChain(t)
	listed, other := common.HexToAddress("0xe1"), common.HexToAddress("0xe2")
	chain.add(other, nil)
	chain.add(listed, nil)
	chain.strategies[accountAddress].approved = false
	// Whoever wrote it into the file answers for its strategy.
	found, err := directoryOf(func(c *DirectoryConfig) { c.Listed = []common.Address{listed} }).Discover(t.Context(), chain)
	if err != nil || len(found) != 2 || found[0].Target != listed || found[0].State != Runs || found[1].Reason != ReasonStrategy {
		t.Fatalf("found %+v: %v", found, err)
	}
	// Without the factory only those of the file are read.
	alone := NewDirectory(DirectoryConfig{Listed: []common.Address{listed, listed}, Sender: serviceAddress})
	chain.executors[listed].caller = common.Address{}
	if found, err = alone.Discover(t.Context(), chain); err != nil || len(found) != 1 || found[0].State != Off {
		t.Fatalf("found %+v: %v", found, err)
	}
	if _, err = NewDirectory(DirectoryConfig{Listed: []common.Address{common.HexToAddress("0xdead")}, Sender: serviceAddress}).Discover(t.Context(), chain); err == nil {
		t.Fatal("an address that is no automation was accepted")
	}
}
