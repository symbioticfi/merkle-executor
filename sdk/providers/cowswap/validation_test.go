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
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

func TestNewValidatesDerivedPolicy(t *testing.T) {
	if _, err := NewAutomatic(provider.Deps{}); err == nil {
		t.Fatal("automatic provider accepted missing chain reader")
	}
	index, high := uint(2), uint(4096)
	for _, tc := range []struct {
		name, want string
		edit       func(*Config)
	}{
		{"action", "action", func(c *Config) { c.Action = "x" }},
		{"expiry", "validitySeconds", func(c *Config) { c.ValiditySeconds = 86401 }},
		{"settlement", "address", func(c *Config) { c.Settlement = "0x00" }},
		{"same token", "tokens must differ", func(c *Config) { c.BuyToken = c.SellToken }},
		{"zero budget", "sellAmount", func(c *Config) { c.SellAmount = "0" }},
		{"negative minimum", "minBuyAmount", func(c *Config) { c.MinBuyAmount = "-1" }},
		{"input out of bounds", "input", func(c *Config) { c.BuyAmountInput = &high }},
		{"duplicate input", "duplicate", func(c *Config) { c.SellAmountInput, c.BuyAmountInput = &index, &index }},
		{"invalid endpoint", "URL", func(c *Config) { c.HTTP.URL = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := negativeConfig("http://127.0.0.1:1")
			tc.edit(&cfg)
			p, err := New(cfg, provider.Deps{Chain: &negativeChain{}})
			if p != nil || err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("provider=%v err=%v", p, err)
			}
		})
	}
	cfg := negativeConfig("http://127.0.0.1:1")
	cfg.ValiditySeconds = 0
	if _, err := New(cfg, provider.Deps{}); err == nil {
		t.Fatal("missing chain reader accepted")
	}
	p, err := New(cfg, provider.Deps{Chain: &negativeChain{}})
	if err != nil || p.cfg.ValiditySeconds != DefaultValiditySeconds {
		t.Fatal("zero validity must select the default", err)
	}
}

func TestPrepareRequiresVerifiedDomainAndQuote(t *testing.T) {
	for _, mode := range []string{"snapshot", "expiry", "domain read", "domain data", "wrong domain", "quote status", "quote id", "buy amount"} {
		t.Run(mode, func(t *testing.T) {
			chainReads, quotes := 0, 0
			chain := reader(func(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
				chainReads++
				switch mode {
				case "domain read":
					return nil, errors.New("RPC unavailable")
				case "domain data":
					return []byte{1}, nil
				case "wrong domain":
					return make([]byte, 32), nil
				}
				return (&negativeChain{}).CallContract(ctx, call, block)
			})
			client := &http.Client{Transport: cowFixtureTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v1/quote" {
					t.Fatalf("invalid quote triggered %s", r.URL.Path)
				}
				quotes++
				w := httptest.NewRecorder()
				if mode == "quote status" {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					q := wire.CowQuoteResponse{Quote: sampleQuote(), ID: 1, Verified: true}
					q.Quote.FeeAmount = "10"
					if mode == "quote id" {
						q.ID = -1
					}
					if mode == "buy amount" {
						q.Quote.BuyAmount = "0"
					}
					if err := json.NewEncoder(w).Encode(q); err != nil {
						t.Fatal(err)
					}
				}
				return w.Result(), nil
			})}
			p, err := fixtureProvider(negativeConfig("http://test.invalid"), provider.Deps{Chain: chain, HTTP: client})
			if err != nil {
				t.Fatal(err)
			}
			s := negativeSnapshot()
			switch mode {
			case "snapshot":
				s.ChainID = nil
			case "expiry":
				s.Timestamp = 1<<32 - 599
			}
			out, err := p.Prepare(t.Context(), s)
			wantReads, wantQuotes := 1, 0
			switch mode {
			case "snapshot", "expiry":
				wantReads = 0
			case "quote status", "quote id", "buy amount":
				wantQuotes = 1
			}
			if err == nil || out.Task != nil || len(out.Actions) != 0 || chainReads != wantReads || quotes != wantQuotes {
				t.Fatalf("reads=%d quotes=%d err=%v output=%+v", chainReads, quotes, err, out)
			}
		})
	}
}

type orderReadFailure struct {
	negativeChain
	fail   string
	groups int
}

func (c *orderReadFailure) BatchRead(ctx context.Context, req []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	c.groups++
	if c.fail == "transport" {
		return nil, errors.New("RPC unavailable")
	}
	out := make([]protocolio.ReadResult, len(req))
	for i, name := range []string{"domain", "filled", "approval"} {
		switch c.fail {
		case name + " read":
			out[i].Err = errors.New("member unavailable")
		case name + " data":
			out[i].Data = []byte{1}
		default:
			out[i].Data, out[i].Err = c.CallContract(ctx, req[i].Call, req[i].Block)
		}
	}
	return out, nil
}

func TestAdvanceRequiresReadableSettlementState(t *testing.T) {
	for _, mode := range []string{"snapshot", "uid", "transport", "domain read", "filled read", "filled data", "approval read", "approval data"} {
		t.Run(mode, func(t *testing.T) {
			c := &orderReadFailure{fail: mode}
			noHTTP := &http.Client{Transport: cowFixtureTransport(func(r *http.Request) (*http.Response, error) {
				t.Fatalf("attempted %s before verifying on-chain state", r.URL.Path)
				return nil, nil
			})}
			p, err := New(negativeConfig("http://test.invalid"), provider.Deps{Chain: c, HTTP: noHTTP})
			if err != nil {
				t.Fatal(err)
			}
			s := negativeSnapshot()
			d := prepared{Account: s.Account, ChainID: "1", PreparedBlock: "11", Order: sampleOrder(), UID: UID(common.Hash{}, s.Account, 1600)}
			wantGroups := 1
			switch mode {
			case "snapshot":
				s.BlockNumber = nil
				wantGroups = 0
			case "uid":
				d.UID = "invalid"
				wantGroups = 0
			}
			progress, err := p.advance(t.Context(), s, d)
			if err == nil || progress.Done || c.groups != wantGroups {
				t.Fatalf("%+v groups=%d err=%v", progress, c.groups, err)
			}
		})
	}
}

func TestEncodePartialFillFlag(t *testing.T) {
	order := sampleOrder()
	order.PartiallyFillable = true
	payload, err := EncodeOrder(order)
	if err != nil || new(big.Int).SetBytes(payload[320:352]).Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("ABI partial fill flag: %x %v", payload, err)
	}
}
