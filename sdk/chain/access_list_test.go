package chain

import (
	"github.com/ethereum/go-ethereum/common"
	"testing"
)

func TestAccessListMustPreserveSuccessfulExecution(t *testing.T) {
	plain := simulationCall{Status: 1, GasUsed: 50_000, ReturnData: []byte{1}, Logs: []simulationLog{{Address: common.Address{1}, Data: []byte{2}}}}
	for _, tc := range []struct {
		name   string
		mutate func(*simulationCall)
		want   bool
	}{
		{"cheaper", func(c *simulationCall) { c.GasUsed-- }, true},
		{"same cost", func(*simulationCall) {}, false},
		{"revert", func(c *simulationCall) { c.GasUsed--; c.Status = 0 }, false},
		{"different output", func(c *simulationCall) { c.GasUsed--; c.ReturnData = []byte{2} }, false},
		{"different logs", func(c *simulationCall) { c.GasUsed--; c.Logs = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed := plain
			tc.mutate(&listed)
			if got := cheaperAccessList(plain, listed); got != tc.want {
				t.Fatalf("use access list=%t, want %t", got, tc.want)
			}
		})
	}
}
