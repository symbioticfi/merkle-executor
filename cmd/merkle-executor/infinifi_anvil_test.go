package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/erc20"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/infinifi"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

// Real RecipeExecutor, Curator compiler output and daemon provider selection.
// Only the local Anvil chain has these fixture runtimes at Ethereum addresses.
func TestAnvilInfiniFiLiquidLane(t *testing.T) {
	if os.Getenv("MERKLE_ANVIL_TEST") != "1" {
		t.Skip("local Anvil only")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	client, endpoint := startServiceAnvil(t, ctx)
	rpc := func(out any, method string, args ...any) {
		t.Helper()
		if err := client.Client().CallContext(ctx, out, method, args...); err != nil {
			t.Fatal(err)
		}
	}
	rpc(nil, "anvil_setChainId", 1)
	var owners []common.Address
	rpc(&owners, "eth_accounts")
	owner := owners[0]
	raw, err := os.ReadFile("../../sdk/recipes/testdata/curator-infinifi.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Account common.Address
		Recipes map[string]struct {
			Recipe     hexutil.Bytes
			RecipeHash common.Hash
		}
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	tree, err := recipes.DecodeTree(raw)
	if err != nil {
		t.Fatal(err)
	}
	account := fixture.Account
	gateway := common.HexToAddress("0x3f04b65Ddbd87f9CE0A2e7Eb24d80e7fb87625b5")
	locking := common.HexToAddress("0x1d95cC100D6Cd9C7BbDbD7Cb328d99b3D6037fF7")
	module := common.HexToAddress("0x7092A43aE5407666C78dBEA657a1891f42b3dFcc")
	redeemer := common.HexToAddress("0xCb1747E89a43DEdcF4A2b831a0D94859EFeC7601")
	iusd := common.HexToAddress("0x48f9e38f3070AD8945DFEae3FA70987722E3D89c")
	usdc := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	token, issuer := loadIssuerArtifact(t, "FixtureShare"), loadIssuerArtifact(t, "FixtureInfiniFi")
	aa, ea := loadServiceArtifact(t, "FixtureAccount"), loadServiceArtifact(t, "RecipeExecutor")
	install := func(a serviceArtifact, targets ...common.Address) {
		t.Helper()
		code, e := client.CallContract(ctx, ethereum.CallMsg{Data: a.Bytecode}, nil)
		if e != nil || len(code) == 0 {
			t.Fatal("fixture runtime", e)
		}
		for _, target := range targets {
			rpc(nil, "anvil_setCode", target, hexutil.Bytes(code))
		}
	}
	install(aa, account)
	install(issuer, gateway, module, redeemer, locking)
	install(token, iusd, usdc)
	executor := serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(ea.Bytecode), servicePack(t, ea, "", owner, account)...)).ContractAddress
	call := func(target common.Address, data []byte) {
		t.Helper()
		serviceSeedTransaction(t, ctx, client, owner, &target, data)
	}
	balance := func(asset common.Address) int64 {
		t.Helper()
		raw, e := client.CallContract(ctx, ethereum.CallMsg{To: &asset, Data: erc20.NewERC20().PackBalanceOf(account)}, nil)
		if e != nil {
			t.Fatal(e)
		}
		return new(big.Int).SetBytes(raw).Int64()
	}
	var roles [][32]byte
	var withdrawal common.Hash
	for _, leaf := range tree.Leaves {
		if bytes.Equal(leaf.Data, infinifi.NewInfiniFi().PackWithdraw(new(big.Int))) {
			withdrawal = leaf.Hash
		} else {
			roles = append(roles, leaf.Hash)
		}
	}
	call(account, servicePack(t, aa, "configure", tree.Root, roles, executor))
	call(executor, recipeexecutor.NewRecipeExecutor().PackSetCaller(owner))
	selectRecipe := func(name string) recipes.Recipe {
		t.Helper()
		f := fixture.Recipes[name]
		r, e := recipes.DecodeRecipe(f.Recipe)
		if e != nil {
			t.Fatal(e)
		}
		if h, e := recipes.HashRecipe(r); e != nil || h != f.RecipeHash {
			t.Fatal("compiler commitment mismatch", name, e)
		}
		call(executor, recipeexecutor.NewRecipeExecutor().PackSetRecipe(r.Queries, r.Steps))
		return r
	}
	selectRecipe("iusd-usdc")
	certificate := servicePermissionCertificate(t, raw, account, account)
	deployment := "Qm" + strings.Repeat("a", 44)
	var ledger atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/merkle/"+strings.ToLower(account.Hex())+"/"+tree.Root.Hex() {
			_, _ = w.Write(certificate)
			return
		}
		var request struct {
			Variables struct {
				Hash  common.Hash
				Owner string
			}
		}
		if r.URL.Path != "/deployments/id/"+deployment || json.NewDecoder(r.Body).Decode(&request) != nil || request.Variables.Owner != strings.ToLower(account.Hex()) {
			t.Error("unexpected subgraph request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rows := ledger.Load().([]map[string]string)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"_meta":           map[string]any{"deployment": deployment, "block": map[string]any{"hash": request.Variables.Hash}, "hasIndexingErrors": false},
			"infinifiAccount": map[string]any{"id": request.Variables.Owner, "unwindCount": strconv.Itoa(len(rows)), "unwinds": rows},
		}})
	}))
	defer server.Close()
	cfg := testCLIConfig("")
	cfg.Chain.ChainID, cfg.Chain.RPCURL = 1, endpoint
	cfg.Chain.InfiniFiSubgraphURL = server.URL + "/deployments/id/" + deployment
	cfg.Curator.URL = server.URL + "/api/v1"
	cfg.Strategies = []string{executor.Hex()}
	cfg.Signer.Address = ""
	env, err := openEnvironment(ctx, writeCLIConfig(t, t.TempDir(), cfg), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer env.close()
	idle := func() {
		t.Helper()
		if _, e := env.planner.Prepare(ctx, env.strategies[0]); !errors.Is(e, provider.ErrNotReady) {
			t.Fatalf("expected idle: %v", e)
		}
	}
	execute := func(n int) uint64 {
		t.Helper()
		plan, e := env.planner.Prepare(ctx, env.strategies[0])
		if e != nil {
			t.Fatal(e)
		}
		if calls, e := recipes.Executions(plan.Calldata); e != nil || len(calls) != n {
			t.Fatal("wrong number of executions", len(calls), n, e)
		}
		receipt := serviceSeedTransaction(t, ctx, client, owner, &executor, plan.Calldata)
		header, e := client.HeaderByHash(ctx, receipt.BlockHash)
		if e != nil {
			t.Fatal(e)
		}
		return header.Time
	}

	idle()
	var rows []map[string]string
	for _, weeks := range []uint32{1, 2, 4, 6, 8, 13} {
		duration := strconv.Itoa(int(weeks))
		recipe := selectRecipe("liusd" + duration + "w-iusd")
		actions, e := recipes.ManagedActions(recipe, tree)
		if e != nil || len(actions) != 2 || !bytes.Equal(actions[1].Leaf.Data, infinifi.NewInfiniFi().PackStartUnwinding(new(big.Int), weeks)) {
			t.Fatal("wrong bucket", e)
		}
		lock := actions[0].Leaf.Target
		install(token, lock)
		call(gateway, servicePack(t, issuer, "setLock", weeks, lock))
		call(locking, servicePack(t, issuer, "setLock", weeks, lock))
		idle()
		call(lock, servicePack(t, token, "mint", account, big.NewInt(1e18)))
		rpc(nil, "evm_increaseTime", 12)
		timestamp := execute(1)
		rows = append(rows, map[string]string{"epochs": duration, "timestamp": strconv.FormatUint(timestamp, 10)})
		if balance(lock) != 0 {
			t.Fatal("locked shares not spent")
		}
		idle()
	}
	ledger.Store(rows)
	selectRecipe("withdraw")
	idle() // All positions are still unwinding.
	for i, amount := range []int64{0, 15e17, 5e17} {
		start, _ := new(big.Int).SetString(rows[i]["timestamp"], 10)
		call(module, servicePack(t, issuer, "setBalance", account, start, big.NewInt(amount)))
	}
	rpc(nil, "evm_increaseTime", 15*7*86400)
	rpc(nil, "evm_mine")
	if _, e := env.planner.Prepare(ctx, env.strategies[0]); e == nil || !strings.Contains(e.Error(), "role") {
		t.Fatal("missing withdrawal role", e)
	}
	call(account, servicePack(t, aa, "configure", tree.Root, [][32]byte{withdrawal}, executor))
	execute(5) // One fully slashed position. All other claims must be in the same batch.
	if balance(iusd) != 5e18 {
		t.Fatal("incorrect iUSD proceeds")
	}
	ledger.Store(rows[:1])
	idle()
	selectRecipe("iusd-usdc")
	// The receipt and funded queue both run without any Graph configuration.
	cfg.Chain.InfiniFiSubgraphURL = ""
	env, err = openEnvironment(ctx, writeCLIConfig(t, t.TempDir(), cfg), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer env.close()
	execute(1)
	if balance(iusd) != 0 || balance(usdc) != 0 {
		t.Fatal("expected a fully queued redemption")
	}
	idle()
	selectRecipe("claimRedemption")
	idle()
	for _, amount := range []int64{1, 4_999_999} {
		call(redeemer, servicePack(t, issuer, "fund", account, big.NewInt(amount)))
		execute(1)
		idle()
	}
	if balance(usdc) != 5_000_000 {
		t.Fatal("partial and final queue claims did not pay the account")
	}
}
