package claims

import (
	"bytes"
	"context"
	"math/big"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/iris"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/nativeclaims"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type chain struct {
	t              *testing.T
	fail           bool
	ready          bool
	maximum        *big.Int
	synchronous    bool
	rejectClaim    bool
	failMaximum    bool
	malformed      string
	failClaim      bool
	readError      error
	failGetter     string
	mellowRequests []mellowRequest
}

func (c *chain) CallContract(_ context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	c.t.Helper()
	if block == nil || block.Int64() != 12 {
		c.t.Fatal("read is not pinned")
	}
	if c.readError != nil && c.failGetter == "" {
		return nil, c.readError
	}
	if c.fail {
		return nil, errors.New("RPC unavailable")
	}
	m, err := contractABI.MethodById(msg.Data[:4])
	if err != nil {
		m, err = mellowABI.MethodById(msg.Data[:4])
		if err != nil {
			return nil, err
		}
	}
	if c.failGetter == m.Name {
		return nil, c.readError
	}
	if c.malformed == m.Name {
		return []byte{1}, nil
	}
	args, err := m.Inputs.Unpack(msg.Data[4:])
	if err != nil {
		return nil, err
	}
	n := int64(0)
	switch m.Name {
	case "claim", "deposit", "mint", "withdraw", "redeem", "claimWithdrawal", "claimDepositRequest", "claimWithdrawRequest0", "claimWithdrawRequest", "claimInstantWithdrawRequest", "claimDepositEscrow", "claimRedeemEscrow", "claimCancelDepositRequest", "claimCancelRedeemRequest":
		if msg.From != common.HexToAddress("0xa1") {
			c.t.Fatal("native preflight sender differs from account")
		}
		if c.failClaim {
			return nil, errors.New("RPC unavailable during claim preflight")
		}
		if c.rejectClaim {
			return nil, errors.New("execution reverted: unavailable")
		}
		return nil, nil
	case "requestsOf":
		if args[0].(common.Address) != common.HexToAddress("0xa1") {
			c.t.Fatal("claim requests belong to another account")
		}
		offset, limit := int(args[1].(*big.Int).Int64()), int(args[2].(*big.Int).Int64())
		if offset >= len(c.mellowRequests) {
			return m.Outputs.Pack([]mellowRequest{})
		}
		return m.Outputs.Pack(c.mellowRequests[offset:min(offset+limit, len(c.mellowRequests))])
	case "maxDeposit", "maxMint", "maxWithdraw", "maxRedeem":
		if c.failMaximum {
			return nil, errors.New("execution reverted: broken maximum")
		}
		if c.maximum != nil {
			return m.Outputs.Pack(c.maximum)
		}
		return m.Outputs.Pack(big.NewInt(100))
	case "getUserNextRequestId":
		n = 4
	case "withdrawPeriod":
		n = 10
	case "getWithdrawalRequest":
		id := args[1].(*big.Int).Int64()
		amount := int64(0)
		if c.ready {
			amount = 100
		}
		timestamp := int64(80)
		if id == 1 {
			timestamp = 95
		}
		claimed := id == 2
		return m.Outputs.Pack(nativeclaims.Struct0{Amount: big.NewInt(amount), Timestamp: big.NewInt(timestamp), Claimed: claimed})
	case "strategy":
		return m.Outputs.Pack(common.HexToAddress("0x51"))
	case "epochNumber":
		n = 2
	case "userDepositsEpochs", "userWithdrawalsEpochs":
		if c.ready {
			n = 10
		}
	case "epochPrice", "epochWithdrawPrice":
		n = 1
	case "epochPendingDeposits", "epochPrefundedDeposits", "epochPendingClaims":
		if args[0].(*big.Int).Int64() != 1 {
			n = 1
		}
	case "claimableDepositRequest", "claimableRedeemRequest", "depositEscrowBalance", "redeemEscrowBalance", "claimableCancelDepositRequest", "claimableCancelRedeemRequest":
		if c.synchronous {
			return nil, errors.New("execution reverted: unsupported selector")
		}
		if c.ready {
			n = 100
		}
	case "withdrawsRequests", "instantWithdrawsRequests":
		if c.ready {
			n = 100
		}
	case "apr0Users":
		return m.Outputs.Pack(big.NewInt(0), big.NewInt(0), big.NewInt(0), big.NewInt(0))
	default:
		c.t.Fatalf("unexpected read %s", m.Name)
	}
	return m.Outputs.Pack(big.NewInt(n))
}
func fixture(t *testing.T, name string, args ...any) (provider.Snapshot, recipes.Recipe, *recipes.Tree) {
	t.Helper()
	lookup := name
	if lookup == "claimWithdrawRequestForEpoch" {
		lookup = "claimWithdrawRequest0"
	}
	contract := contractABI
	if name == "claim" {
		contract = mellowABI
	}
	data, err := contract.Pack(lookup, args...)
	if err != nil {
		t.Fatal(err)
	}
	mask := make([]byte, len(data))
	switch name {
	case "claim":
		for i := mellowTimestampOffset + 28; i < len(data); i++ {
			mask[i] = 255
		}
	case "deposit", "mint", "withdraw", "redeem", "claimWithdrawal", "claimDepositRequest", "claimWithdrawRequestForEpoch":
		for i := 4; i < 36; i++ {
			mask[i] = 255
		}
	}
	leaf := recipes.Leaf{Target: common.HexToAddress("0x50"), Value: new(big.Int), Data: data, DataMask: mask}
	leaf.Hash, err = recipes.HashLeaf(leaf)
	if err != nil {
		t.Fatal(err)
	}
	ty := func(name string) abi.Type {
		v, e := abi.NewType(name, "", nil)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	packed, err := (abi.Arguments{{Type: ty("uint256")}, {Type: ty("bytes32[]")}, {Type: ty("uint256[][]")}}).Pack(big.NewInt(1), [][32]byte{leaf.Hash}, [][]*big.Int{{}})
	if err != nil {
		t.Fatal(err)
	}
	r := recipes.Recipe{Steps: [][]byte{append([]byte{recipes.Manage}, packed...)}}
	s := provider.Snapshot{ChainID: big.NewInt(1), BlockNumber: big.NewInt(12), Account: common.HexToAddress("0xa1"), Timestamp: 100}
	return s, r, &recipes.Tree{Root: leaf.Hash, Leaves: []recipes.Leaf{leaf}}
}
func TestSelectsReadyParetoEpoch(t *testing.T) {
	for _, method := range []string{"claimDepositRequest", "claimWithdrawRequestForEpoch"} {
		t.Run(method, func(t *testing.T) {
			s, r, tree := fixture(t, method, big.NewInt(0))
			out, err := (&Provider{chain: &chain{t: t, ready: true}}).PrepareRecipe(context.Background(), s, r, tree, nil)
			if err != nil || len(out) != 1 {
				t.Fatalf("outputs %d: %v", len(out), err)
			}
			if new(big.Int).SetBytes(out[0].Actions["0:0"][4:36]).Int64() != 1 {
				t.Fatal("unsettled epoch selected")
			}
		})
	}
}
func TestEmptyIsIdleButFailedRPCIsAnError(t *testing.T) {
	s, r, tree := fixture(t, "claimWithdrawal", big.NewInt(0))
	for _, fail := range []bool{false, true} {
		_, err := (&Provider{chain: &chain{t: t, fail: fail}}).PrepareRecipe(context.Background(), s, r, tree, nil)
		if err == nil || errors.Is(err, provider.ErrNotReady) == fail {
			t.Fatalf("fail=%v error=%v", fail, err)
		}
	}
}
func TestSelectsReadyNoonIDsAsIndependentStatelessOutputs(t *testing.T) {
	s, r, tree := fixture(t, "claimWithdrawal", big.NewInt(0))
	originalRecipe := bytes.Clone(r.Steps[0])
	originalPermission := bytes.Clone(tree.Leaves[0].Data)
	p, err := NewAutomatic(provider.Deps{Chain: &chain{t: t, ready: true}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.RecipeRequirements(s, r, tree)
	if err != nil || len(req.Actions) != 1 || req.Actions[0] != "0:0" || len(req.Inputs) != 0 {
		t.Fatalf("native claim ownership: %+v, %v", req, err)
	}
	out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("want two standalone claims, got %d", len(out))
	}
	for i, id := range []int64{0, 3} {
		execution := out[i]
		if execution.Task != nil || len(execution.Data) != 0 || len(execution.Inputs)+len(execution.Results)+len(execution.SkipSteps) != 0 || len(execution.Actions) != 1 {
			t.Fatalf("claim retained settlement or unauthorized state: %+v", execution)
		}
		if new(big.Int).SetBytes(execution.Actions["0:0"][4:36]).Int64() != id {
			t.Fatal("wrong ready ID")
		}
	}
	clear(out[0].Actions["0:0"])
	if new(big.Int).SetBytes(out[1].Actions["0:0"][4:36]).Int64() != 3 || !bytes.Equal(tree.Leaves[0].Data, originalPermission) || !bytes.Equal(r.Steps[0], originalRecipe) {
		t.Fatal("prepared claim aliases a sibling, permission or recipe")
	}
}
func TestOnlySingleUnconditionalClaimMatches(t *testing.T) {
	_, r, tree := fixture(t, "claimWithdrawal", big.NewInt(0))
	r.Steps = append(r.Steps, r.Steps[0])
	if _, ok, err := match(provider.Snapshot{}, r, tree); err != nil || ok {
		t.Fatalf("multi-claim recipe matched %v", err)
	}
}

func TestAsyncClaimsSupplyNativeMaximumWithoutRecipeReads(t *testing.T) {
	account := common.HexToAddress("0xa1")
	for _, method := range []string{"deposit", "mint", "withdraw", "redeem"} {
		t.Run(method, func(t *testing.T) {
			args := []any{big.NewInt(0), account}
			if method == "withdraw" || method == "redeem" {
				args = append(args, account)
			}
			s, r, tree := fixture(t, method, args...)
			if len(r.Queries) != 0 || len(r.Steps) != 1 {
				t.Fatal("claim recipe contains reads")
			}
			p := &Provider{chain: &chain{t: t, ready: true, maximum: big.NewInt(75)}}
			req, err := p.RecipeRequirements(s, r, tree)
			if err != nil || len(req.Values) != 0 || len(req.Inputs) != 0 || len(req.Actions) != 1 {
				t.Fatalf("claim must require calldata only: %+v %v", req, err)
			}
			out, err := p.PrepareRecipe(context.Background(), s, r, tree, nil)
			if err != nil || len(out) != 1 {
				t.Fatalf("ready async claim: %v", err)
			}
			data := out[0].Actions["0:0"]
			if new(big.Int).SetBytes(data[4:36]).Cmp(big.NewInt(75)) != 0 {
				t.Fatal("did not use native maximum")
			}
			if !bytes.Equal(data[36:], tree.Leaves[0].Data[36:]) || new(big.Int).SetBytes(tree.Leaves[0].Data[4:36]).Sign() != 0 {
				t.Fatal("changed recipient/controller or permission")
			}
		})
	}
}

func TestAsyncClaimsStayIdleWithoutEntitlementOrCapacity(t *testing.T) {
	account := common.HexToAddress("0xa1")
	s, r, tree := fixture(t, "withdraw", big.NewInt(0), account, account)
	for _, state := range []chain{
		{t: t},
		{t: t, ready: true, maximum: new(big.Int)},
		{t: t, ready: true, rejectClaim: true},
	} {
		out, err := (&Provider{chain: &state}).PrepareRecipe(context.Background(), s, r, tree, nil)
		if !errors.Is(err, provider.ErrNotReady) || len(out) != 0 {
			t.Fatalf("unavailable claim: %v %v", out, err)
		}
	}
}

func TestBrokenNativeMaximumFailsPreparation(t *testing.T) {
	account := common.HexToAddress("0xa1")
	s, r, tree := fixture(t, "withdraw", big.NewInt(0), account, account)
	_, err := (&Provider{chain: &chain{t: t, ready: true, failMaximum: true}}).PrepareRecipe(context.Background(), s, r, tree, nil)
	if err == nil || errors.Is(err, provider.ErrNotReady) {
		t.Fatalf("broken maximum was treated as empty: %v", err)
	}
}

func TestOrdinarySynchronousOperationIsNotPreparedAsAClaim(t *testing.T) {
	account := common.HexToAddress("0xa1")
	other := common.HexToAddress("0xbad")
	for _, tc := range []struct {
		method   string
		receiver common.Address
		owner    common.Address
	}{
		{"deposit", other, common.Address{}},
		{"mint", other, common.Address{}},
		{"withdraw", account, account},
		{"withdraw", other, account},
		{"withdraw", account, other},
		{"redeem", other, account},
		{"redeem", account, other},
	} {
		t.Run(tc.method+"/"+tc.receiver.Hex()+"/"+tc.owner.Hex(), func(t *testing.T) {
			args := []any{new(big.Int), tc.receiver}
			if tc.method == "withdraw" || tc.method == "redeem" {
				args = append(args, tc.owner)
			}
			s, r, tree := fixture(t, tc.method, args...)
			for _, synchronous := range []bool{true, false} {
				out, err := (&Provider{chain: &chain{t: t, ready: true, synchronous: synchronous}}).PrepareRecipe(t.Context(), s, r, tree, nil)
				if !synchronous && (tc.receiver != account || tc.owner != (common.Address{}) && tc.owner != account) {
					if err == nil || err.Error() != "claim recipient or controller is not the account" {
						t.Fatalf("async claim accepted a foreign receiver/controller: %+v %v", out, err)
					}
					continue
				}
				if synchronous {
					if err != nil || len(out) != 1 {
						t.Fatalf("unmatched synchronous call: %v", err)
					}
					if len(out[0].Actions)+len(out[0].Inputs)+len(out[0].Results)+len(out[0].SkipSteps)+len(out[0].Data) != 0 || out[0].Task != nil {
						t.Fatalf("synchronous call became a claim: %+v", out[0])
					}
				} else if err != nil || len(out) != 1 || len(out[0].Actions) != 1 {
					t.Fatalf("authorized async claim was lost: %+v %v", out, err)
				}
			}
		})
	}
}

func TestClaimReadPreservesContextCancellationCause(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			s, r, tree := fixture(t, "claimWithdrawal", new(big.Int))
			p := &Provider{chain: &chain{t: t, readError: errors.Errorf("transport interrupted: %w", cause)}}
			_, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if !errors.Is(err, cause) {
				t.Fatalf("claim read lost cancellation cause: %v", err)
			}
		})
	}
}

type failedClaimRead struct{}

func (*failedClaimRead) Error() string  { return "rate limit exceeded secret-provider-message" }
func (*failedClaimRead) ErrorCode() int { return -32005 }

func TestClaimReadNamesGetterAndPreservesSafeRPCDiagnostics(t *testing.T) {
	s, r, tree := fixture(t, "claimWithdrawal", new(big.Int))
	cause := new(failedClaimRead)
	p := &Provider{chain: &chain{t: t, readError: cause}}
	_, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
	if err == nil || !errors.Is(err, cause) {
		t.Fatalf("failed claim read lost its cause: %v", err)
	}
	for _, want := range []string{"getUserNextRequestId", "eth_call", "0x8d29d30e", "rpc_code=-32005", "rate limit"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("claim diagnostic missing %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), "secret-") {
		t.Fatal("claim diagnostic exposed provider text")
	}
}

func TestPinnedIDDoesNotPreventOtherReadyIDsFromBeingScanned(t *testing.T) {
	s, r, tree := fixture(t, "claimWithdrawal", big.NewInt(3))
	clear(tree.Leaves[0].DataMask)
	// Hash the newly fixed permission and bind the same leaf into the recipe.
	old := tree.Leaves[0].Hash
	tree.Leaves[0].Hash, _ = recipes.HashLeaf(tree.Leaves[0])
	tree.Root = tree.Leaves[0].Hash
	r.Steps[0] = bytes.ReplaceAll(r.Steps[0], old[:], tree.Root[:])
	out, err := (&Provider{chain: &chain{t: t, ready: true}}).PrepareRecipe(context.Background(), s, r, tree, nil)
	if err != nil || len(out) != 1 {
		t.Fatalf("fixed ID: %v %d", err, len(out))
	}
	if new(big.Int).SetBytes(out[0].Actions["0:0"][4:36]).Int64() != 3 {
		t.Fatal("changed fixed ID")
	}
}

func TestFixedNativeAmountMustMatchMaximum(t *testing.T) {
	account := common.HexToAddress("0xa1")
	for _, amount := range []int64{0, 74, 75, 100} {
		t.Run(big.NewInt(amount).String(), func(t *testing.T) {
			s, r, tree := fixture(t, "redeem", big.NewInt(amount), account, account)
			clear(tree.Leaves[0].DataMask)
			old := tree.Leaves[0].Hash
			tree.Leaves[0].Hash, _ = recipes.HashLeaf(tree.Leaves[0])
			tree.Root = tree.Leaves[0].Hash
			r.Steps[0] = bytes.ReplaceAll(r.Steps[0], old[:], tree.Root[:])
			out, err := (&Provider{chain: &chain{t: t, ready: true, maximum: big.NewInt(75)}}).PrepareRecipe(t.Context(), s, r, tree, nil)
			if amount != 75 {
				if !errors.Is(err, provider.ErrNotReady) || len(out) != 0 {
					t.Fatalf("fixed amount changed to native maximum: %+v %v", out, err)
				}
				return
			}
			if err != nil || len(out) != 1 || !bytes.Equal(out[0].Actions["0:0"], tree.Leaves[0].Data) || out[0].Task != nil {
				t.Fatalf("matching fixed amount was not preserved: %+v %v", out, err)
			}
		})
	}
}

func TestMalformedReadsAndPreflightTransportFailuresAreErrors(t *testing.T) {
	account := common.HexToAddress("0xa1")
	for _, method := range []string{"getUserNextRequestId", "getWithdrawalRequest", "claimableRedeemRequest", "maxRedeem", "preflight"} {
		t.Run(method, func(t *testing.T) {
			s, r, tree := fixture(t, "claimWithdrawal", new(big.Int))
			if strings.Contains(method, "Redeem") {
				s, r, tree = fixture(t, "redeem", new(big.Int), account, account)
			}
			state := &chain{t: t, ready: true, malformed: method, failClaim: method == "preflight"}
			out, err := (&Provider{chain: state}).PrepareRecipe(t.Context(), s, r, tree, nil)
			if err == nil || errors.Is(err, provider.ErrNotReady) || len(out) != 0 {
				t.Fatalf("invalid claim evidence became idle or usable: %+v %v", out, err)
			}
		})
	}
}

func TestStandaloneIssuerClaimsFollowAccountEntitlement(t *testing.T) {
	account := common.HexToAddress("0xa1")
	for _, tc := range []struct {
		method string
		args   []any
	}{
		{"claimWithdrawRequest", nil},
		{"claimInstantWithdrawRequest", nil},
		{"claimDepositEscrow", []any{account, account}},
		{"claimRedeemEscrow", []any{account}},
		{"claimCancelDepositRequest", []any{big.NewInt(3), account, account}},
		{"claimCancelRedeemRequest", []any{big.NewInt(3), account, account}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			s, r, tree := fixture(t, tc.method, tc.args...)
			backend := &chain{t: t, ready: true}
			p, err := NewAutomatic(provider.Deps{Chain: backend})
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if err != nil || len(out) != 1 || out[0].Task != nil || !bytes.Equal(out[0].Actions["0:0"], tree.Leaves[0].Data) {
				t.Fatalf("claim changed the authorized call: %+v, %v", out, err)
			}
			backend.ready = false
			out, err = p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if !errors.Is(err, provider.ErrNotReady) || len(out) != 0 {
				t.Fatalf("claim without entitlement: %+v, %v", out, err)
			}
		})
	}
}

func TestEscrowRecipientMustBeTheAccount(t *testing.T) {
	foreign := common.HexToAddress("0x1234")
	for _, tc := range []struct {
		method string
		args   []any
	}{
		{"claimDepositEscrow", []any{foreign, foreign}},
		{"claimRedeemEscrow", []any{foreign}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			s, r, tree := fixture(t, tc.method, tc.args...)
			out, err := (&Provider{chain: &chain{t: t, ready: true}}).PrepareRecipe(t.Context(), s, r, tree, nil)
			if err == nil || !strings.Contains(err.Error(), "recipient") || len(out) != 0 {
				t.Fatalf("foreign recipient returned outputs %v, error %v", out, err)
			}
		})
	}
}

type codedClaimRevert struct{}

func (codedClaimRevert) Error() string  { return "EVM revert" }
func (codedClaimRevert) ErrorCode() int { return 3 }

func TestCodedRevertOnlySkipsUnsupportedEntitlement(t *testing.T) {
	owner := common.HexToAddress("0xa1")
	s, r, tree := fixture(t, "redeem", new(big.Int), owner, owner)
	for _, method := range []string{"claimableRedeemRequest", "maxRedeem"} {
		p := &Provider{chain: &chain{t: t, ready: true, failGetter: method, readError: codedClaimRevert{}}}
		out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
		if method == "maxRedeem" {
			if !errors.Is(err, codedClaimRevert{}) || len(out) != 0 {
				t.Fatalf("broken maxRedeem returned %+v and %v", out, err)
			}
		} else if err != nil || len(out) != 1 || len(out[0].Actions) != 0 {
			t.Fatalf("unsupported entitlement produced a claim: %+v %v", out, err)
		}
	}
}

func TestCancellationDuringIssuerDiscovery(t *testing.T) {
	for _, tc := range []struct {
		claim, getter string
		indexed       bool
	}{
		{"claimWithdrawal", "withdrawPeriod", true},
		{"claimWithdrawal", "getWithdrawalRequest", true},
		{"claimDepositRequest", "strategy", true},
		{"claimDepositRequest", "epochNumber", true},
		{"claimDepositRequest", "epochPrice", true},
		{"claimWithdrawRequest", "strategy", false},
		{"claimWithdrawRequest", "withdrawsRequests", false},
		{"claimWithdrawRequest", "apr0Users", false},
	} {
		t.Run(tc.claim+"/"+tc.getter, func(t *testing.T) {
			var args []any
			if tc.indexed {
				args = []any{new(big.Int)}
			}
			s, r, tree := fixture(t, tc.claim, args...)
			p := &Provider{chain: &chain{t: t, ready: true, failGetter: tc.getter, readError: context.Canceled}}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if !errors.Is(err, context.Canceled) || len(out) != 0 {
				t.Fatalf("interrupted %s emitted %+v, err=%v", tc.getter, out, err)
			}
		})
	}
}

type canceledBatch struct{ *chain }

func (c canceledBatch) BatchRead(context.Context, []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	return nil, context.Canceled
}

func TestDiscoveryBatchCancellation(t *testing.T) {
	s, r, tree := fixture(t, "claimWithdrawal", new(big.Int))
	p := &Provider{chain: canceledBatch{&chain{t: t, ready: true}}}
	out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
	if !errors.Is(err, context.Canceled) || len(out) != 0 {
		t.Fatalf("canceled page yielded %+v (%v)", out, err)
	}
}

func TestClaimProviderDispatchAndPermissionValidation(t *testing.T) {
	if _, err := NewAutomatic(provider.Deps{}); err == nil {
		t.Fatal("missing reader accepted")
	}
	for _, tc := range []struct {
		name    string
		invalid bool
	}{
		{"unrelated getter", false},
		{"guarded query", false},
		{"unknown selector", false},
		{"conditional", false},
		{"mutable recipient", true},
		{"mutable selector", true},
		{"truncated calldata", true},
		{"missing tree", true},
		{"unpinned", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, tree := fixture(t, "deposit", new(big.Int), common.HexToAddress("0xa1"))
			leaf := &tree.Leaves[0]
			switch tc.name {
			case "unrelated getter":
				s, r, tree = fixture(t, "withdrawPeriod")
				leaf = &tree.Leaves[0]
			case "guarded query":
				r.Queries = [][]byte{{}}
			case "unknown selector":
				copy(leaf.Data, []byte{0xff, 0xff, 0xff, 0xff})
			case "conditional":
				r.Steps[0][32] = 0
			case "mutable recipient":
				leaf.DataMask[36] = 0xff
			case "mutable selector":
				leaf.DataMask[0] = 0xff
			case "truncated calldata":
				s, r, tree = fixture(t, "claimWithdrawal", new(big.Int))
				leaf = &tree.Leaves[0]
				leaf.Data = leaf.Data[:4]
				leaf.DataMask = leaf.DataMask[:4]
			case "unpinned":
				s.BlockNumber = nil
			}
			original := leaf.Hash
			leaf.Hash, _ = recipes.HashLeaf(*leaf)
			tree.Root = leaf.Hash
			r.Steps[0] = bytes.ReplaceAll(r.Steps[0], original[:], leaf.Hash[:])
			if tc.name == "missing tree" {
				tree = nil
			}
			p, err := NewAutomatic(provider.Deps{Chain: &chain{t: t}})
			if err != nil {
				t.Fatal(err)
			}
			req, reqErr := p.RecipeRequirements(s, r, tree)
			if tc.name != "unpinned" && ((reqErr != nil) != tc.invalid || len(req.Actions) != 0 || len(req.Inputs) != 0) {
				t.Fatalf("ownership %+v, err=%v", req, reqErr)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if tc.invalid {
				if err == nil || len(out) != 0 {
					t.Fatalf("invalid recipe produced %+v, err=%v", out, err)
				}
				return
			}
			if err != nil || len(out) != 1 || len(out[0].Actions) != 0 {
				t.Fatalf("output %+v, err=%v", out, err)
			}
		})
	}
}

// Getter argument errors must fail before submitting any reads, including when
// only a later item on a discovery page has an invalid argument.
func TestClaimReadsRejectIncompleteGetterArguments(t *testing.T) {
	s, _, tree := fixture(t, "claimWithdrawal", new(big.Int))
	target := tree.Leaves[0].Target
	p := &Provider{}
	if _, err := p.read(t.Context(), s, target, "getWithdrawalRequest", s.Account); err == nil {
		t.Fatal("single request accepted a missing request ID")
	}
	if _, err := p.readAll(t.Context(), s, target, "getWithdrawalRequest", [][]any{{s.Account, new(big.Int)}, {s.Account}}); err == nil {
		t.Fatal("batch accepted a missing request ID")
	}
}

func TestAutomaticRoutesIrisProceeds(t *testing.T) {
	s, r, tree := fixture(t, "claim", common.HexToAddress("0xa1"), []uint32{0})
	leaf := &tree.Leaves[0]
	leaf.Target = common.HexToAddress("0x77310475712D7a127D694B3e9D186d9f4a423bd9")
	leaf.Data = iris.NewIris().PackClaim(common.Address{}, new(big.Int), s.Account, s.Account)
	leaf.DataMask = make([]byte, len(leaf.Data))
	for i := 4; i < 68; i++ {
		leaf.DataMask[i] = 255
	}
	original := leaf.Hash
	var err error
	leaf.Hash, err = recipes.HashLeaf(*leaf)
	if err != nil {
		t.Fatal(err)
	}
	tree.Root = leaf.Hash
	r.Steps[0] = bytes.ReplaceAll(r.Steps[0], original[:], leaf.Hash[:])
	p, err := NewAutomatic(provider.Deps{Chain: &chain{t: t}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.RecipeRequirements(s, r, tree)
	if err != nil || len(req.Inputs) != 0 || len(req.Actions) != 1 || req.Actions[0] != "0:0" {
		t.Fatalf("Iris claim ownership: %+v, %v", req, err)
	}
	if _, err := p.PrepareRecipe(t.Context(), s, r, tree, nil); err == nil || !strings.Contains(err.Error(), "Iris claims require a pinned contract nonce reader") {
		t.Fatalf("automatic claim did not use the Iris loan scan: %v", err)
	}
}

func TestMellowClaimsOnlyFundedTimestamps(t *testing.T) {
	account := common.HexToAddress("0xa1")
	s, r, tree := fixture(t, "claim", account, []uint32{0})
	requests := make([]mellowRequest, 17)
	for i := range requests {
		requests[i] = mellowRequest{Timestamp: big.NewInt(int64(100 + i)), Shares: big.NewInt(1), Assets: big.NewInt(9)}
	}
	requests[16].IsClaimable = true
	chain := &chain{t: t, mellowRequests: requests}
	p, err := NewAutomatic(provider.Deps{Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.PrepareRecipe(context.Background(), s, r, tree, nil)
	if err != nil || len(out) != 1 {
		t.Fatalf("expected one funded claim, got %d: %v", len(out), err)
	}
	data := out[0].Actions["0:0"]
	args, err := mellowABI.Methods["claim"].Inputs.Unpack(data[4:])
	if err != nil || args[0] != account || len(args[1].([]uint32)) != 1 || args[1].([]uint32)[0] != 116 {
		t.Fatalf("unexpected claim: %x: %v", data, err)
	}
	requests[16].IsClaimable = false
	if _, err := p.PrepareRecipe(context.Background(), s, r, tree, nil); !errors.Is(err, provider.ErrNotReady) {
		t.Fatalf("unfunded requests should remain idle: %v", err)
	}
	_, r, tree = fixture(t, "claim", common.HexToAddress("0xbeef"), []uint32{0})
	if _, err := p.PrepareRecipe(context.Background(), s, r, tree, nil); err == nil || errors.Is(err, provider.ErrNotReady) {
		t.Fatalf("a different recipient must be rejected: %v", err)
	}
}
