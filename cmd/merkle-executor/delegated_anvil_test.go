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
	"strings"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	erc20 "github.com/symbioticfi/merkle-executor/sdk/bindings/erc20"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func TestAnvilServiceDelegatedBatch(t *testing.T) {
	testServiceCaller(t, "delegated")
}

func TestAnvilServiceAccessManager(t *testing.T) {
	for _, mode := range []string{"immediate", "denied", "delayed"} {
		t.Run(mode, func(t *testing.T) { testServiceCaller(t, mode) })
	}
}

func testServiceCaller(t *testing.T, mode string) {
	if os.Getenv("MERKLE_ANVIL_TEST") != "1" {
		t.Skip("local Anvil only")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	client, endpoint := startServiceAnvil(t, ctx)
	var wallets []common.Address
	if err := client.Client().CallContext(ctx, &wallets, "eth_accounts"); err != nil {
		t.Fatal(err)
	}
	owner, recipient := wallets[0], wallets[1]
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	caller := crypto.PubkeyToAddress(key.PublicKey)
	if err := client.Client().CallContext(ctx, nil, "anvil_setBalance", caller, "0xde0b6b3a7640000"); err != nil {
		t.Fatal(err)
	}
	if mode == "delegated" {
		var runtime struct {
			Address     common.Address
			Runtime     hexutil.Bytes
			RuntimeHash common.Hash
		}
		raw, err := os.ReadFile("../../sdk/recipes/testdata/anvil/MetaMaskDelegator.json")
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, &runtime); err != nil {
			t.Fatal(err)
		}
		if crypto.Keccak256Hash(runtime.Runtime) != runtime.RuntimeHash {
			t.Fatal("invalid delegation fixture")
		}
		for address, code := range map[common.Address][]byte{runtime.Address: runtime.Runtime, caller: types.AddressToDelegation(runtime.Address)} {
			if err := client.Client().CallContext(ctx, nil, "anvil_setCode", address, hexutil.Bytes(code)); err != nil {
				t.Fatal(err)
			}
		}
	}
	authority := caller
	var managerArtifact serviceArtifact
	if mode != "delegated" {
		managerArtifact = loadServiceArtifact(t, "AccessManager")
		authority = serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(managerArtifact.Bytecode), servicePack(t, managerArtifact, "", owner)...)).ContractAddress
		delay := uint32(0)
		if mode == "delayed" {
			delay = 60
		}
		if mode != "denied" {
			serviceSeedTransaction(t, ctx, client, owner, &authority, servicePack(t, managerArtifact, "grantRole", uint64(3), caller, delay))
		}
	}
	aa, ta, ea := loadServiceArtifact(t, "FixtureAccount"), loadServiceArtifact(t, "FixtureToken"), loadServiceArtifact(t, "RecipeExecutor")
	accounts := []common.Address{
		serviceSeedTransaction(t, ctx, client, owner, nil, aa.Bytecode).ContractAddress,
		serviceSeedTransaction(t, ctx, client, owner, nil, aa.Bytecode).ContractAddress,
	}
	token := serviceSeedTransaction(t, ctx, client, owner, nil, ta.Bytecode).ContractAddress
	cfg := testCLIConfig(t.TempDir())
	cfg.Mode, cfg.Chain.RPCURL, cfg.Strategies = "send", endpoint, nil
	cfg.Signer.Address = caller.Hex()
	permissions := map[string][]byte{}
	for i, account := range accounts {
		address := serviceSeedTransaction(t, ctx, client, owner, nil, append(bytes.Clone(ea.Bytecode), servicePack(t, ea, "", owner, account)...)).ContractAddress
		cfg.Strategies = append(cfg.Strategies, strings.ToLower(address.Hex()))
		destination := recipient
		if i == 0 {
			destination = accounts[1]
		}
		data := erc20.NewERC20().PackTransfer(destination, new(big.Int))
		mask := make([]byte, len(data))
		for j := 36; j < len(mask); j++ {
			mask[j] = 0xff
		}
		leaf := recipes.Leaf{Target: token, Value: new(big.Int), Data: data, DataMask: mask}
		leaf.Hash, err = recipes.HashLeaf(leaf)
		if err != nil {
			t.Fatal(err)
		}
		serviceSeedTransaction(t, ctx, client, owner, &account, servicePack(t, aa, "configure", leaf.Hash, [][32]byte{leaf.Hash}, address))
		result := new(big.Int).Lsh(big.NewInt(2), 216)
		query := issuerStep(t, 0, []string{"address", "bytes", "uint256[]", "uint256"}, token, erc20.NewERC20().PackBalanceOf(account), []*big.Int{}, new(big.Int))[1:]
		r := recipes.Recipe{Queries: [][]byte{query}, Steps: [][]byte{
			issuerStep(t, recipes.Read, []string{"uint256"}, new(big.Int)),
			issuerStep(t, recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, result, [][32]byte{leaf.Hash}, [][]*big.Int{{new(big.Int).Or(new(big.Int).Lsh(big.NewInt(36), 224), result)}}),
		}}
		serviceSeedTransaction(t, ctx, client, owner, &address, executor.NewRecipeExecutor().PackSetCaller(authority))
		serviceSeedTransaction(t, ctx, client, owner, &address, executor.NewRecipeExecutor().PackSetRecipe(r.Queries, r.Steps))
		if mode != "delegated" {
			methods := executor.NewRecipeExecutor().GetABI().Methods
			selectors := [][4]byte{[4]byte(methods["execute"].ID)}
			serviceSeedTransaction(t, ctx, client, owner, &authority, servicePack(t, managerArtifact, "setTargetFunctionRole", address, selectors, uint64(3)))
		}
		permission, err := json.Marshal(map[string]any{"root": leaf.Hash.Hex(), "chainId": 31337, "adapter": recipient.Hex(), "vault": owner.Hex(), "actions": []any{}, "leaves": []any{map[string]any{"hash": leaf.Hash.Hex(), "target": token.Hex(), "value": "zero", "data": hexutil.Encode(data), "dataMask": hexutil.Encode(mask), "proof": []string{}}}})
		if err != nil {
			t.Fatal(err)
		}
		permissions["/api/v1/merkle/"+strings.ToLower(account.Hex())+"/"+leaf.Hash.Hex()] = servicePermissionCertificate(t, permission, account, account)
	}
	serviceSeedTransaction(t, ctx, client, owner, &token, servicePack(t, ta, "mint", accounts[0], big.NewInt(25)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, ok := permissions[r.URL.Path]; ok {
			_, _ = w.Write(data)
		} else {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg.Curator.URL = server.URL + "/api/v1"
	path := writeCLIConfig(t, t.TempDir(), cfg)
	var output bytes.Buffer
	planErr := planBot(ctx, path, &output)
	if mode == "denied" || mode == "delayed" {
		if planErr == nil || !strings.Contains(planErr.Error(), "immediate") {
			t.Fatalf("accepted unavailable grant: %v", planErr)
		}
		if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
			t.Fatal("denied planning sent a transaction")
		}
		return
	}
	if planErr != nil {
		t.Fatal(planErr)
	}
	var plan struct {
		To   common.Address
		Data hexutil.Bytes
		Plan keeper.ExecutionPlan
	}
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.To != authority || len(plan.Plan.Members) != 2 {
		t.Fatal("plan omitted idle executor activated by predecessor")
	}
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
		t.Fatal("plan submitted a transaction")
	}
	t.Setenv(cfg.Signer.KeyEnv, hex.EncodeToString(crypto.FromECDSA(key)))
	if mode == "immediate" {
		// One wei is below Anvil's base fee floor, so ready work must stay held.
		cfg.TxManager.TargetBaseFeeGwei, cfg.TxManager.MaxFeeWait = 1e-9, time.Hour
		runService(t, ctx, writeCLIConfig(t, t.TempDir(), cfg), "idle", 2)
		if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 0 {
			t.Fatalf("held work was sent: nonce %d, %v", nonce, err)
		}
		cfg.TxManager.TargetBaseFeeGwei = 30
		path = writeCLIConfig(t, t.TempDir(), cfg)
	}
	startServiceConfirmationMining(t, ctx, client, caller)
	runService(t, ctx, path, "ok", 2)
	transaction := serviceTransaction(t, ctx, client, caller, 0)
	if transaction.To() == nil || *transaction.To() != authority || !bytes.Equal(transaction.Data(), plan.Data) {
		t.Fatal("not the planned transaction")
	}
	if nonce, err := client.NonceAt(ctx, caller, nil); err != nil || nonce != 1 {
		t.Fatalf("expected one transaction: nonce %d, %v", nonce, err)
	}
	amount, err := client.CallContract(ctx, ethereum.CallMsg{To: &token, Data: erc20.NewERC20().PackBalanceOf(recipient)}, nil)
	if err != nil || new(big.Int).SetBytes(amount).Cmp(big.NewInt(25)) != 0 {
		t.Fatalf("later executor did not consume earlier proceeds: %v", err)
	}

}
