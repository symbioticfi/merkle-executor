package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	erc20 "github.com/symbioticfi/merkle-executor/sdk/bindings/erc20"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func loadIssuerArtifact(t *testing.T, name string) serviceArtifact {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "issuers", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		ABI      json.RawMessage
		Bytecode hexutil.Bytes
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	parsed, err := abi.JSON(bytes.NewReader(document.ABI))
	if err != nil {
		t.Fatal(err)
	}
	return serviceArtifact{ABI: parsed, Bytecode: document.Bytecode}
}

func issuerStep(t *testing.T, operation uint8, names []string, values ...any) []byte {
	t.Helper()
	args := make(abi.Arguments, len(names))
	for i, name := range names {
		value, err := abi.NewType(name, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		args[i] = abi.Argument{Type: value}
	}
	payload, err := args.Pack(values...)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte{operation}, payload...)
}

func TestAnvilIssuerRecipeRequestThenClaim(t *testing.T) {
	testAnvilIssuerRecipeRequestThenClaim(t, false)
}

func TestAnvilNativeClaimFillsMaximumWithoutRecipeReads(t *testing.T) {
	testAnvilIssuerRecipeRequestThenClaim(t, true)
}

func testAnvilIssuerRecipeRequestThenClaim(t *testing.T, discover bool) {
	t.Helper()
	if os.Getenv("MERKLE_ANVIL_TEST") != "1" {
		t.Skip("set MERKLE_ANVIL_TEST=1 for full local issuer lifecycle integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, endpoint := startServiceAnvil(t, ctx)
	var owners []common.Address
	if err := client.Client().CallContext(ctx, &owners, "eth_accounts"); err != nil || len(owners) == 0 {
		t.Fatalf("local fixture account unavailable: %v", err)
	}
	owner := owners[0]
	accountArtifact := loadServiceArtifact(t, "FixtureAccount")
	outputArtifact := loadServiceArtifact(t, "FixtureToken")
	executorArtifact := loadServiceArtifact(t, "RecipeExecutor")
	shareArtifact := loadIssuerArtifact(t, "FixtureShare")
	issuerArtifact := loadIssuerArtifact(t, "FixtureAsyncIssuer")
	account := serviceSeedTransaction(t, ctx, client, owner, nil, accountArtifact.Bytecode).ContractAddress
	asset := serviceSeedTransaction(t, ctx, client, owner, nil, outputArtifact.Bytecode).ContractAddress
	share := serviceSeedTransaction(t, ctx, client, owner, nil, shareArtifact.Bytecode).ContractAddress
	issuer := serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(issuerArtifact.Bytecode), servicePack(t, issuerArtifact, "", asset, share)...)).ContractAddress
	deployExecutor := func() common.Address {
		return serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(executorArtifact.Bytecode), servicePack(t, executorArtifact, "", owner, account)...)).ContractAddress
	}
	requestExecutor, claimExecutor := deployExecutor(), deployExecutor()
	serviceSeedTransaction(t, ctx, client, owner, &share, servicePack(t, shareArtifact, "setVault", asset, issuer))
	serviceSeedTransaction(t, ctx, client, owner, &asset, servicePack(t, outputArtifact, "mint", issuer, big.NewInt(200)))

	// Only a new random key funded on this ephemeral local chain signs bot calls.
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	caller := crypto.PubkeyToAddress(key.PublicKey)
	if err := client.Client().CallContext(ctx, nil, "anvil_setBalance", caller, "0xde0b6b3a7640000"); err != nil {
		t.Fatal(err)
	}
	tokens, executors := erc20.NewERC20(), executor.NewRecipeExecutor()
	newLeaf := func(target common.Address, data []byte, offset int) recipes.Leaf {
		mask := make([]byte, len(data))
		for i := offset; i < offset+32; i++ {
			mask[i] = 0xff
		}
		leaf := recipes.Leaf{Target: target, Value: new(big.Int), Data: data, DataMask: mask}
		leaf.Hash, err = recipes.HashLeaf(leaf)
		if err != nil {
			t.Fatal(err)
		}
		return leaf
	}
	leaves := []recipes.Leaf{
		newLeaf(share, tokens.PackApprove(issuer, new(big.Int)), 36),
		newLeaf(issuer, servicePack(t, issuerArtifact, "requestRedeem", new(big.Int), account, account), 4),
		newLeaf(issuer, servicePack(t, issuerArtifact, "redeem", new(big.Int), account, account), 4),
	}
	pair := func(a, b common.Hash) common.Hash {
		if a.Cmp(b) > 0 {
			a, b = b, a
		}
		return crypto.Keccak256Hash(a[:], b[:])
	}
	branch := pair(leaves[1].Hash, leaves[2].Hash)
	root := pair(leaves[0].Hash, branch)
	leaves[0].Proof = []common.Hash{branch}
	leaves[1].Proof = []common.Hash{leaves[2].Hash, leaves[0].Hash}
	leaves[2].Proof = []common.Hash{leaves[1].Hash, leaves[0].Hash}
	for _, address := range []common.Address{requestExecutor, claimExecutor} {
		serviceSeedTransaction(t, ctx, client, owner, &account, servicePack(t, accountArtifact, "configure", root, [][32]byte{leaves[0].Hash, leaves[1].Hash, leaves[2].Hash}, address))
		serviceSeedTransaction(t, ctx, client, owner, &address, executors.PackSetCaller(caller))
	}
	result := new(big.Int).Lsh(big.NewInt(2), 216)
	query := func(target common.Address, data []byte) []byte {
		return issuerStep(t, 0, []string{"address", "bytes", "uint256[]", "uint256"}, target, data, []*big.Int{}, new(big.Int))[1:]
	}
	bind := func(offset int64) *big.Int {
		return new(big.Int).Or(new(big.Int).Lsh(big.NewInt(offset), 224), result)
	}
	requestRecipe := recipes.Recipe{Queries: [][]byte{query(share, tokens.PackBalanceOf(account))}, Steps: [][]byte{
		issuerStep(t, recipes.Read, []string{"uint256"}, big.NewInt(0)),
		issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, result,
			[][32]byte{leaves[0].Hash, leaves[1].Hash, leaves[0].Hash}, [][]*big.Int{{bind(36)}, {bind(4)}, {new(big.Int).Lsh(big.NewInt(36), 224)}}),
	}}
	claimRecipe := recipes.Recipe{Queries: [][]byte{query(issuer, servicePack(t, issuerArtifact, "maxRedeem", account))}, Steps: [][]byte{
		issuerStep(t, recipes.Read, []string{"uint256"}, big.NewInt(0)),
		issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, result, [][32]byte{leaves[2].Hash}, [][]*big.Int{{bind(4)}}),
	}}
	if discover {
		claimRecipe = recipes.Recipe{Steps: [][]byte{
			issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, big.NewInt(1), [][32]byte{leaves[2].Hash}, [][]*big.Int{{}}),
		}}
	}
	serviceSeedTransaction(t, ctx, client, owner, &requestExecutor, executors.PackSetRecipe(requestRecipe.Queries, requestRecipe.Steps))
	serviceSeedTransaction(t, ctx, client, owner, &claimExecutor, executors.PackSetRecipe(claimRecipe.Queries, claimRecipe.Steps))

	directory := t.TempDir()
	cfg := testCLIConfig(directory)
	cfg.Mode, cfg.Chain.RPCURL, cfg.Signer.Address = "send", endpoint, caller.Hex()
	permissionLeaves := make([]any, len(leaves))
	for i, leaf := range leaves {
		proof := make([]string, len(leaf.Proof))
		for j, sibling := range leaf.Proof {
			proof[j] = sibling.Hex()
		}
		permissionLeaves[i] = map[string]any{"hash": leaf.Hash.Hex(), "target": leaf.Target.Hex(), "value": "zero", "data": hexutil.Encode(leaf.Data), "dataMask": hexutil.Encode(leaf.DataMask), "proof": proof}
	}
	permission, err := json.Marshal(map[string]any{"root": root.Hex(), "chainId": 31337, "adapter": issuer.Hex(), "vault": account.Hex(), "actions": []any{}, "leaves": permissionLeaves})
	if err != nil {
		t.Fatal(err)
	}
	permission = servicePermissionCertificate(t, permission, account, account)
	permissionServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/merkle/"+strings.ToLower(account.Hex())+"/"+root.Hex() || r.URL.RawQuery != "" {
			t.Error("wrong active-root permission request")
		}
		_, _ = w.Write(permission)
	}))
	defer permissionServer.Close()
	cfg.Curator.URL = permissionServer.URL + "/api/v1"
	cfg.Strategies = []string{strings.ToLower(requestExecutor.Hex()), strings.ToLower(claimExecutor.Hex())}
	cfg.StrategyIntervals = map[string]time.Duration{requestExecutor.Hex(): 6 * time.Hour}
	path := writeCLIConfig(t, directory, cfg)
	env, err := openEnvironment(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.close()
	if env.strategies[0].Config.Interval != 6*time.Hour || env.strategies[1].Config.Interval != time.Minute {
		t.Fatal("request interval must leave the claim on its default schedule")
	}
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(key)))

	startServiceConfirmationMining(t, ctx, client, caller)
	run := func(outcome string, count int) {
		runService(t, ctx, path, outcome, count)
	}
	read := func(target common.Address, contract serviceArtifact, method string, args ...any) *big.Int {
		raw, err := client.CallContract(ctx, ethereum.CallMsg{To: &target, Data: servicePack(t, contract, method, args...)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		values, err := contract.ABI.Unpack(method, raw)
		if err != nil || len(values) != 1 {
			t.Fatalf("decode fixture %s: %v", method, err)
		}
		return values[0].(*big.Int)
	}
	assertIdle := func() {
		t.Helper()

		if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
			t.Fatalf("idle recipes consumed a nonce: nonce=%d error=%v", nonce, err)
		}
	}
	run("idle", 2)
	assertIdle()
	serviceSeedTransaction(t, ctx, client, owner, &share, servicePack(t, shareArtifact, "mint", account, big.NewInt(100)))
	run("ok", 1)
	requested := serviceTransaction(t, ctx, client, caller, 0)
	if requested.To() == nil || *requested.To() != requestExecutor {
		t.Fatal("request used a different executor")
	}
	if read(issuer, issuerArtifact, "pendingShares", account).Int64() != 100 || read(issuer, issuerArtifact, "maxRedeem", account).Sign() != 0 || read(share, shareArtifact, "allowance", account, issuer).Sign() != 0 || read(asset, outputArtifact, "balanceOf", account).Sign() != 0 {
		t.Fatal("request did not consume exact allowance and retain issuer-owned pending shares")
	}

	run("idle", 2) // Restart while the issuer is pending must not submit another request.
	if read(issuer, issuerArtifact, "requestCount").Int64() != 1 {
		t.Fatal("restart duplicated redemption request")
	}
	serviceSeedTransaction(t, ctx, client, owner, &issuer, servicePack(t, issuerArtifact, "finalize", account))
	if discover {
		var output bytes.Buffer
		if err := planBot(ctx, path, &output); err != nil {
			t.Fatal("native maximum claim did not reach host planning", err)
		}
		var response struct {
			Plan keeper.ExecutionPlan `json:"plan"`
		}
		if err := json.Unmarshal(output.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Plan.Members) != 1 || response.Plan.Members[0].Name != cfg.Strategies[1] {
			t.Fatal("claim planner selected another executor")
		}
		plan := response.Plan.Members[0].Plan
		args, err := executors.GetABI().Methods["execute"].Inputs.Unpack(plan.Calldata[4:])
		if err != nil {
			t.Fatal(err)
		}
		queries, steps, inputs := args[0].([][]byte), args[1].([][]byte), args[2].([]*big.Int)
		if len(queries) != 0 || len(steps) != 1 || len(inputs) != 0 || !bytes.Equal(steps[0], claimRecipe.Steps[0]) {
			t.Fatal("claim discovery changed the committed no-read recipe")
		}
		if len(plan.Outputs) != 6 || len(plan.Outputs[3]) != 1 {
			t.Fatal("native claim did not produce one execution")
		}
		claim := plan.Outputs[3][0]
		if claim.Task != nil || len(claim.Inputs)+len(claim.SkipSteps) != 0 || !bytes.Equal(claim.Actions["0:0"], servicePack(t, issuerArtifact, "redeem", big.NewInt(100), account, account)) {
			t.Fatal("native provider did not fill the exact authorized maximum")
		}
	}
	run("ok", 1) // Separate claim strategy may now own the same account and nonce lane.
	claimed := serviceTransaction(t, ctx, client, caller, 1)
	if claimed.Hash() == requested.Hash() {
		t.Fatal("claim reused the request transaction")
	}
	if read(issuer, issuerArtifact, "maxRedeem", account).Sign() != 0 || read(asset, outputArtifact, "balanceOf", account).Int64() != 200 || read(issuer, issuerArtifact, "claimCount").Int64() != 1 {
		t.Fatal("claim failed to redeem the exact committed 100 shares")
	}
	run("idle", 2)
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 2 {
		t.Fatalf("completed lifecycle repeated across restart: nonce=%d error=%v", nonce, err)
	}

}
