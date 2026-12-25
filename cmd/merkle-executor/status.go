package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

// reasonFailing is said of one that runs, but whose last tries all failed.
const (
	reasonFailing = "failing"
	failingAfter  = 5
)

// status answers which automations this service runs. It holds public facts only:
// no endpoints, amounts or error texts.
type status struct {
	chainID uint64
	sender  common.Address
	listed  map[common.Address]bool

	mu     sync.Mutex
	list   []recipes.Found
	readAt time.Time
	seen   map[string]*seenAutomation
}

type seenAutomation struct {
	checkedAt time.Time
	failures  int
	hash      common.Hash
	sentAt    time.Time
}

func newStatus(chainID uint64, sender common.Address, listed map[common.Address]bool) *status {
	return &status{chainID: chainID, sender: sender, listed: listed, seen: map[string]*seenAutomation{}}
}

// found takes the last list that was read. Anybody can make an automation, so one
// that isn't listed counts only once an approved strategy let it in.
func (s *status) found(list []recipes.Found, readAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list, s.readAt = nil, readAt
	seen := map[string]*seenAutomation{}
	for _, one := range list {
		letIn := one.State == recipes.Runs || one.State == recipes.Refused && (one.Reason == recipes.ReasonApproval || one.Reason == recipes.ReasonAdmission)
		if one.State == recipes.Foreign || !letIn && !s.listed[one.Target] {
			continue
		}
		s.list = append(s.list, one)
		name := nameOf(one.Target)
		if seen[name] = s.seen[name]; seen[name] == nil {
			seen[name] = &seenAutomation{}
		}
	}
	s.seen = seen
}

// observe takes each outcome of the keeper.
func (s *status) observe(name, outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if one := s.seen[name]; one != nil {
		one.checkedAt = time.Now()
		if outcome == "error" {
			one.failures++
		} else {
			one.failures = 0
		}
	}
}

func (s *status) confirmed(name string, hash common.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if one := s.seen[name]; one != nil {
		one.hash, one.sentAt = hash, time.Now()
	}
}

func (s *status) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	type sent struct {
		Hash common.Hash `json:"hash"`
		At   string      `json:"at"`
	}
	type automation struct {
		Address   common.Address     `json:"address"`
		Account   common.Address     `json:"account"`
		State     recipes.FoundState `json:"state"`
		Reason    *string            `json:"reason"`
		CheckedAt *string            `json:"checkedAt"`
		Sent      *sent              `json:"sent"`
	}
	at := func(when time.Time) string { return when.UTC().Format(time.RFC3339) }
	s.mu.Lock()
	automations := make([]automation, 0, len(s.list))
	for _, found := range s.list {
		one := automation{Address: found.Target, Account: found.Account, State: found.State}
		if found.Reason != "" {
			one.Reason = &found.Reason
		}
		seen := s.seen[nameOf(found.Target)]
		if found.State == recipes.Runs && seen.failures >= failingAfter {
			failing := reasonFailing
			one.Reason = &failing
		}
		if !seen.checkedAt.IsZero() {
			checked := at(seen.checkedAt)
			one.CheckedAt = &checked
		}
		if !seen.sentAt.IsZero() {
			one.Sent = &sent{Hash: seen.hash, At: at(seen.sentAt)}
		}
		automations = append(automations, one)
	}
	readAt := at(s.readAt)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		ChainID     uint64         `json:"chainId"`
		Sender      common.Address `json:"sender"`
		ReadAt      string         `json:"readAt"`
		Automations []automation   `json:"automations"`
	}{s.chainID, s.sender, readAt, automations})
}

func nameOf(target common.Address) string { return strings.ToLower(target.Hex()) }
