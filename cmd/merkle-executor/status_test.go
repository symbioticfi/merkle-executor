package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/symbioticfi/merkle-executor/internal/observability"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func askStatus(t *testing.T, s *status) map[string]any {
	t.Helper()
	answer := httptest.NewRecorder()
	observability.NewMetrics().Server("", s).Handler.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/status", nil))
	var body map[string]any
	if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil || answer.Code != http.StatusOK {
		t.Fatalf("status %d: %s", answer.Code, answer.Body)
	}
	return body
}

func TestStatusSaysWhatRunsAndWhatIsMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account, sender := common.HexToAddress("0xacc"), common.HexToAddress("0x5e")
		one := func(i byte, state recipes.FoundState, reason string) recipes.Found {
			return recipes.Found{Target: common.Address{19: i}, Account: account, State: state, Reason: reason}
		}
		s := newStatus(1, sender, map[common.Address]bool{{19: 7}: true, {19: 8}: true})
		start := time.Now()
		s.found([]recipes.Found{
			one(1, recipes.Runs, ""), one(2, recipes.Refused, recipes.ReasonApproval), one(3, recipes.Refused, recipes.ReasonAdmission),
			// Anybody can make these. Nobody let them in.
			one(4, recipes.Refused, recipes.ReasonStrategy), one(5, recipes.Refused, recipes.ReasonGrants), one(6, recipes.Off, ""),
			one(9, recipes.Refused, recipes.ReasonProgram), one(10, recipes.Refused, recipes.ReasonUnread),
			// The service was told to run these two.
			one(7, recipes.Off, ""), one(8, recipes.Foreign, ""),
		}, start)
		body := askStatus(t, s)
		if body["chainId"] != float64(1) || body["sender"] != "0x000000000000000000000000000000000000005e" || body["readAt"] != start.UTC().Format(time.RFC3339) {
			t.Fatal(body)
		}
		var got []string
		for _, entry := range body["automations"].([]any) {
			fields := entry.(map[string]any)
			reason, _ := fields["reason"].(string)
			got = append(got, fields["address"].(string)[41:]+" "+fields["state"].(string)+" "+reason)
			if fields["account"] != "0x0000000000000000000000000000000000000acc" || fields["checkedAt"] != nil || fields["sent"] != nil {
				t.Fatal(fields)
			}
		}
		if strings.Join(got, ",") != "1 runs ,2 refused approval,3 refused admission,7 off " {
			t.Fatal(got)
		}
	})
}

func TestStatusSaysWhenOneWasCheckedAndWhatWentThrough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := common.HexToAddress("0xe1")
		s := newStatus(1, common.HexToAddress("0x5e"), nil)
		s.found([]recipes.Found{{Target: target, State: recipes.Runs}}, time.Now())
		name := strings.ToLower(target.Hex())
		first := func() map[string]any { return askStatus(t, s)["automations"].([]any)[0].(map[string]any) }

		for range 4 {
			s.observe(name, "error")
		}
		if one := first(); one["checkedAt"] != time.Now().UTC().Format(time.RFC3339) || one["reason"] != nil {
			t.Fatal("a few failures are nothing to say", one)
		}
		s.observe(name, "error")
		if one := first(); one["state"] != "runs" || one["reason"] != "failing" || one["sent"] != nil {
			t.Fatal(one)
		}
		time.Sleep(time.Hour)
		s.confirmed(name, common.HexToHash("0xabc"))
		s.observe(name, "ok")
		sent := first()["sent"].(map[string]any)
		if first()["reason"] != nil || sent["hash"] != common.HexToHash("0xabc").Hex() || sent["at"] != time.Now().UTC().Format(time.RFC3339) {
			t.Fatal(first())
		}
		// One that is gone and comes back isn't said to have run before.
		s.found(nil, time.Now())
		s.found([]recipes.Found{{Target: target, State: recipes.Runs}}, time.Now())
		if first()["sent"] != nil {
			t.Fatal(first())
		}
	})
}

// Nothing is sent in this mode, so nothing may say that it runs.
func TestStatusIsSilentWhileOnlySimulating(t *testing.T) {
	answer := httptest.NewRecorder()
	observability.NewMetrics().Server("", nil).Handler.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/status", nil))
	if answer.Code != http.StatusNotFound {
		t.Fatal(answer.Code)
	}
}

func TestAutomationsTellTheStatusOnlyWhatWasRead(t *testing.T) {
	var records []string
	chain := &chainOf{found: []recipes.Found{{Target: common.Address{1}, Caller: common.Address{7}, State: recipes.Runs}}}
	a := testAutomations(chain, &records)
	told := 0
	a.told = func(found []recipes.Found, at time.Time) {
		told++
		if len(found) != 1 || at.IsZero() {
			t.Fatal(found, at)
		}
	}
	if _, err := a.read(t.Context()); err != nil {
		t.Fatal(err)
	}
	chain.down, a.interval = true, 0
	a.refresh(context.Background(), new(keeper.Keeper))
	if told != 1 {
		t.Fatalf("told %d times", told)
	}
}
