package cowswap

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	sb "github.com/symbioticfi/merkle-executor/sdk/bindings/cowsettlement"
	ab "github.com/symbioticfi/merkle-executor/sdk/bindings/merkleaccount"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

type reader func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)

func (f reader) CallContract(c context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
	return f(c, m, b)
}
func (f reader) HeaderByNumber(_ context.Context, b *big.Int) (*types.Header, error) {
	return testHeader(b), nil
}
func testHeader(b *big.Int) *types.Header {
	timestamp := uint64(1000)
	if b.Int64() >= 14 {
		timestamp = 2000
	}
	return &types.Header{Number: new(big.Int).Set(b), Time: timestamp}
}
func addr(n int64) common.Address { return common.BigToAddress(big.NewInt(n)) }
func sampleOrder() wire.CowOrder {
	return wire.CowOrder{SellToken: addr(1).Hex(), BuyToken: addr(2).Hex(), Receiver: addr(3).Hex(), From: addr(3).Hex(), SellAmount: "990", BuyAmount: "1980", FeeAmount: "0", ValidTo: 1600, AppData: (common.Hash{}).Hex(), Kind: "sell", PartiallyFillable: false, SellTokenBalance: "erc20", BuyTokenBalance: "erc20", SigningScheme: "eip1271", Signature: "0x"}
}
func sampleQuote() wire.CowOrder {
	q := sampleOrder()
	_, hash := appData(defaultSlippageBPS)
	q.AppData = hash.Hex()
	return q
}
func fixtureProvider(c Config, deps provider.Deps) (*Provider, error) {
	p, err := New(c, deps)
	if err != nil {
		return nil, err
	}
	p.volumeBPS = func(context.Context, *big.Int, common.Address, common.Address) (uint64, error) { return 0, nil }
	return p, nil
}
func TestCoWViemDigestAndUIDGolden(t *testing.T) {
	o := sampleOrder()
	buffer, e := EncodeOrder(o)
	if e != nil {
		t.Fatal(e)
	}
	if len(buffer) != 416 {
		t.Fatal("wrong account hash preimage length")
	}
	digest := protocolio.Digest(protocolio.Domain("Gnosis Protocol", "v2", big.NewInt(1), addr(4)), crypto.Keccak256Hash(buffer))
	if digest.Hex() != "0xbd75e6e37218661e5ace0e957199172a6b42ef2a8783a36afa4ca94d62b3d895" {
		t.Fatalf("wrong typed digest %s", digest)
	}
	if UID(digest, addr(3), 1600) != "0xbd75e6e37218661e5ace0e957199172a6b42ef2a8783a36afa4ca94d62b3d895000000000000000000000000000000000000000300000640" {
		t.Fatal("UID is not digest/owner/big-endian expiry")
	}
}
func TestAmbiguousPostReconcilesAcrossTicksAndRequiresConfirmedFill(t *testing.T) {
	for _, postStatus := range []int{http.StatusBadGateway, http.StatusCreated} {
		t.Run(http.StatusText(postStatus), func(t *testing.T) {
			testReconcileAmbiguousPost(t, postStatus)
		})
	}
}

func testReconcileAmbiguousPost(t *testing.T, postStatus int) {
	t.Helper()
	account := addr(3)
	domain := protocolio.Domain("Gnosis Protocol", "v2", big.NewInt(1), addr(4))
	posts, gets, quotes := 0, 0, 0
	exists := false
	status := "open"
	approved := false
	filled := big.NewInt(0)
	var submitted wire.CowOrder
	uid := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/quote":
			quotes++
			if r.Method != http.MethodPost {
				t.Error("quote method")
			}
			var request wire.CowQuoteRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.SigningScheme != "eip1271" || request.From != account.Hex() || request.SellAmountBeforeFee != "1000" || request.ValidTo != 1600 {
				t.Error("wrong quote request")
			}
			q := sampleQuote()
			q.BuyAmount = "2000"
			q.FeeAmount = "10"
			_ = json.NewEncoder(w).Encode(wire.CowQuoteResponse{Quote: q, ID: 1, Verified: true})
		case r.URL.Path == "/api/v1/orders":
			posts++
			if r.Method != http.MethodPost {
				t.Error("post method")
			}
			if e := json.NewDecoder(r.Body).Decode(&submitted); e != nil {
				t.Error(e)
			}
			if submitted.SigningScheme != "eip1271" || submitted.Signature != "0x" || submitted.FeeAmount != "0" || submitted.PartiallyFillable || submitted.SellAmount != "1000" {
				t.Error("wrong account order")
			}
			if crypto.Keccak256Hash([]byte(submitted.AppData)).Hex() != submitted.AppDataHash || submitted.QuoteID != 1 {
				t.Error("POST omitted prepared full appData/hash/quote identity")
			}
			exists = true
			w.WriteHeader(postStatus)
			_, _ = w.Write([]byte(`"truncated UID`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/orders/"):
			gets++
			if !exists {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path != "/api/v1/orders/"+uid {
				t.Error("UID changed across ticks")
			}
			_ = json.NewEncoder(w).Encode(wire.CowOrderStatus{UID: uid, Owner: account.Hex(), Status: status, SellAmount: "1000", BuyAmount: "1980", ValidTo: 1600})
		default:
			t.Errorf("unexpected HTTP path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	chain := reader(func(_ context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
		if b == nil || b.Int64() != 12 && b.Int64() != 13 && b.Int64() != 14 {
			t.Error("read not pinned")
		}
		if *m.To == addr(4) {
			a := sb.NewCowSettlement().GetABI()
			method, e := a.MethodById(m.Data[:4])
			if e != nil {
				return nil, e
			}
			switch method.Name {
			case "domainSeparator":
				return method.Outputs.Pack(domain)
			case "filledAmount":
				return method.Outputs.Pack(filled)
			}
		}
		if *m.To == account {
			a := ab.NewMerkleAccount().GetABI()
			method, e := a.MethodById(m.Data[:4])
			if e != nil {
				return nil, e
			}
			if method.Name != "signatures" {
				t.Error("expected signatures read")
			}
			return method.Outputs.Pack(approved)
		}
		t.Fatal("wrong target")
		return nil, nil
	})
	sellInput, buyInput := uint(0), uint(1)
	cfg := Config{SellAmountInput: &sellInput, BuyAmountInput: &buyInput, HTTP: protocolio.HTTPConfig{URL: srv.URL}, Settlement: addr(4).Hex(), SellToken: addr(1).Hex(), BuyToken: addr(2).Hex(), SellAmount: "1000", MinBuyAmount: "1800", ValiditySeconds: 600, Action: "1:0"}
	deps := provider.Deps{Chain: chain, HTTP: srv.Client()}
	p, e := fixtureProvider(cfg, deps)
	if e != nil {
		t.Fatal(e)
	}
	snap := provider.Snapshot{ChainID: big.NewInt(1), BlockNumber: big.NewInt(12), Account: account, Timestamp: 1000, BlockHash: testHeader(big.NewInt(12)).Hash()}
	out, e := p.Prepare(context.Background(), snap)
	if e != nil {
		t.Fatal(e)
	}
	if out.Inputs[0] != "1000" || out.Inputs[1] != "1980" {
		t.Fatal("recipe inputs differ from gross authorized order")
	}
	if posts != 0 || gets != 0 {
		t.Fatal("Prepare submitted or polled external order")
	}
	var d prepared
	_ = json.Unmarshal(out.Data, &d)
	uid = d.UID
	signABI := ab.NewMerkleAccount().GetABI()
	args, err := signABI.Methods["sign"].Inputs.Unpack(out.Actions[cfg.Action][4:])
	if err != nil {
		t.Fatal(err)
	}
	event := signABI.Events["Sign"]
	data, err := event.Inputs.NonIndexed().Pack(args[1], args[2])
	if err != nil {
		t.Fatal(err)
	}
	tx := common.HexToHash("0xaa")
	log := types.Log{Address: account, Topics: []common.Hash{event.ID, d.Digest, domain}, Data: data, TxHash: tx, BlockNumber: 12, BlockHash: snap.BlockHash}
	snap.Execution = &provider.Execution{TxHash: tx, BlockNumber: snap.BlockNumber, BlockHash: snap.BlockHash, Logs: []types.Log{log}}
	if _, e = out.Task.Advance(t.Context(), snap); e == nil {
		t.Fatal("pre-authorization snapshot accepted")
	}
	snap.BlockNumber = big.NewInt(13)
	snap.BlockHash = testHeader(snap.BlockNumber).Hash()
	if _, e = out.Task.Advance(t.Context(), snap); e == nil || posts != 0 {
		t.Fatal("unapproved digest posted")
	}
	approved = true
	gets = 0
	result, e := out.Task.Advance(t.Context(), snap)
	if e != nil || result.Done || result.Reference != uid || posts != 1 {
		t.Fatalf("ambiguous post not retained: %+v %v", result, e)
	}
	result, e = out.Task.Advance(t.Context(), snap)
	if e != nil || result.Done || result.Reference != uid || posts != 1 || gets != 2 {
		t.Fatalf("next tick duplicated or lost order: %+v %v, posts=%d gets=%d", result, e, posts, gets)
	}
	if quotes != 1 {
		t.Fatal("settlement obtained a fresh quote")
	}
	status = "fulfilled"
	result, e = out.Task.Advance(t.Context(), snap)
	if e != nil || result.Done {
		t.Fatal("API fulfilled accepted without confirmed on-chain fill")
	}
	filled = big.NewInt(1000)
	result, e = out.Task.Advance(t.Context(), snap)
	if e != nil || !result.Done || result.Outcome != "settled" {
		t.Fatalf("confirmed full fill not complete: %+v %v", result, e)
	}
	filled = big.NewInt(0)
	snap.BlockNumber = big.NewInt(14)
	snap.Timestamp = 2000
	snap.BlockHash = testHeader(snap.BlockNumber).Hash()
	result, e = out.Task.Advance(t.Context(), snap)
	if e != nil || !result.Done || result.Outcome != "expired" {
		t.Fatalf("confirmed expiry did not finish as expired: %+v %v", result, e)
	}
	snap.BlockNumber = big.NewInt(13)
	snap.Timestamp = 1000
	snap.BlockHash = testHeader(snap.BlockNumber).Hash()
	filled = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	result, e = out.Task.Advance(t.Context(), snap)
	if e == nil || result.Done {
		t.Fatal("invalidation sentinel marked fulfilled")
	}
}

func TestEncodeOrderFieldBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*wire.CowOrder)
	}{
		{"sell token", func(o *wire.CowOrder) { o.SellToken = "" }},
		{"buy token", func(o *wire.CowOrder) { o.BuyToken = "" }},
		{"receiver", func(o *wire.CowOrder) { o.Receiver = "" }},
		{"sell amount", func(o *wire.CowOrder) { o.SellAmount = "-1" }},
		{"buy amount", func(o *wire.CowOrder) { o.BuyAmount = "-1" }},
		{"fee", func(o *wire.CowOrder) { o.FeeAmount = "-1" }},
		{"app data", func(o *wire.CowOrder) { o.AppData = "0x1234" }},
		{"negative expiry", func(o *wire.CowOrder) { o.ValidTo = -1 }},
		{"overflowing expiry", func(o *wire.CowOrder) { o.ValidTo = 1 << 32 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := sampleOrder()
			tc.change(&order)
			if encoded, err := EncodeOrder(order); err == nil || encoded != nil {
				t.Fatalf("invalid order produced %x (%v)", encoded, err)
			}
		})
	}
}
