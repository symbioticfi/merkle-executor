package liquidlanerfq

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	reactor "github.com/symbioticfi/merkle-executor/sdk/bindings/liquidlanereactor"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

func TestAdvanceRequiresSnapshotIdentityAndReadableGates(t *testing.T) {
	for _, mode := range []string{"snapshot", "different chain", "earlier block", "batch transport", "eip712Domain", "isUsedNonce RPC", "isUsedNonce", "signatures RPC", "balanceOf RPC", "allowance RPC"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			out, s := h.authorized(t)
			switch mode {
			case "snapshot":
				s.ChainID = nil
			case "different chain":
				s.ChainID = big.NewInt(2)
			case "earlier block":
				s.BlockNumber = big.NewInt(9)
			case "batch transport":
				h.p.chain = &batchChain{testChain: h.c, failBatch: true}
			default:
				h.c.fail = mode
			}
			progress, err := out.Task.Advance(t.Context(), s)
			if err == nil || progress.Done || h.posts != 0 || h.gets != 0 {
				t.Fatalf("unverified gates advanced order: %+v %v", progress, err)
			}
		})
	}
}

func TestPrepareMapsInputBudgetAndValidatesSnapshot(t *testing.T) {
	h := newHarness(t)
	cfg := h.cfg
	index := uint(5)
	cfg.AmountInInput = &index
	p, err := New(cfg, provider.Deps{Chain: h.c, HTTP: h.server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := p.Prepare(t.Context(), provider.Snapshot{}); err == nil || out.Task != nil || h.c.calls != 0 {
		t.Fatal("invalid snapshot used a getter", err)
	}
	out, err := p.Prepare(t.Context(), h.s)
	if err != nil || out.Inputs[index] != "1000" || out.Task == nil || h.posts != 0 {
		t.Fatalf("budget mapping: %+v %v", out.Inputs, err)
	}
}

func TestRequestAuthorizationRejectsInvalidNumericShape(t *testing.T) {
	h := newHarness(t)
	out, err := h.p.Prepare(t.Context(), h.s)
	if err != nil {
		t.Fatal(err)
	}
	var d prepared
	if err := json.Unmarshal(out.Data, &d); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*reactor.IReactorRequest)
	}{
		{"missing output", func(r *reactor.IReactorRequest) { r.Outputs = nil }},
		{"nil nonce", func(r *reactor.IReactorRequest) { r.Nonce = nil }},
		{"negative amount", func(r *reactor.IReactorRequest) { r.AmountIn = big.NewInt(-1) }},
		{"wide deadline", func(r *reactor.IReactorRequest) { r.Deadline = new(big.Int).Lsh(big.NewInt(1), 256) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := d.Request
			tc.edit(&request)
			data, digest, err := authorization(protocolio.Domain("Reactor", "1", h.s.ChainID, h.p.reactor), request)
			if err == nil || data != nil || digest != (common.Hash{}) {
				t.Fatal("invalid request authorized", data, digest, err)
			}
		})
	}
	if err := strictJSON([]byte(`{} {}`), new(map[string]any)); err == nil {
		t.Fatal("accepted trailing authority object")
	}
}

func TestTransactionHintWaitsForNonceAtSnapshot(t *testing.T) {
	h := newHarness(t)
	out, s := h.authorized(t)
	var d prepared
	if err := json.Unmarshal(out.Data, &d); err != nil {
		t.Fatal(err)
	}
	h.addEvent(t, d, 12, false)
	h.c.used = false
	progress, err := out.Task.Advance(t.Context(), s)
	if err != nil || progress.Done || progress.Outcome != "awaiting-receipt" || h.c.receiptReads != 0 || h.posts != 0 {
		t.Fatalf("premature settlement: %+v %v", progress, err)
	}
	h.c.used = true
	progress, err = out.Task.Advance(t.Context(), s)
	if err != nil || !progress.Done || progress.Outcome != "settled" || h.c.receiptReads != 1 || h.posts != 0 {
		t.Fatalf("lost settlement identity: %+v %v", progress, err)
	}
}
