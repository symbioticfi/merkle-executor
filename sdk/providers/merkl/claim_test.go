package merkl

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	binding "github.com/symbioticfi/merkle-executor/sdk/bindings/merkldistributor"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func TestClaimEncodingMatchesBinding(t *testing.T) {
	account := addr(100)
	for _, count := range []int{1, 2, 32} {
		users := make([]common.Address, count)
		tokens := make([]common.Address, count)
		capacities := make([]int, count)
		amounts := make([]*big.Int, count)
		reserved := make([][][32]byte, count)
		lengths := make([]int, count)
		for i := range count {
			users[i], tokens[i] = account, addr(int64(i+1))
			capacities[i] = []int{64, 0, 7}[i%3]
			lengths[i] = capacities[i] - i%(1+capacities[i])
			amounts[i] = new(big.Int).Lsh(big.NewInt(int64(i+1)), 200)
			reserved[i] = make([][32]byte, capacities[i])
			for j := range lengths[i] {
				reserved[i][j] = crypto.Keccak256Hash([]byte{byte(i), byte(j)})
			}
		}
		reference := binding.NewMerklDistributor().PackClaim(users, tokens, amounts, reserved)
		head := 4 + int(binary.BigEndian.Uint64(reference[124:132])) + 32
		buf, err := newClaimBuffer(account, tokens, capacities, len(reference))
		if err != nil {
			t.Fatal(err)
		}
		for i, n := range lengths {
			dst := buf.fill(i, amounts[i], n)
			for j := range n {
				copy(dst[32*j:], reserved[i][j][:])
			}
			pos := head + int(binary.BigEndian.Uint64(reference[head+32*i+24:]))
			big.NewInt(int64(n)).FillBytes(reference[pos : pos+32])
		}
		if !bytes.Equal(buf.data, reference) {
			t.Fatalf("%d-token claim changed the binding encoding or unused proof slots", count)
		}
	}
}

func TestProofInputAndIndependentHash(t *testing.T) {
	account, token := addr(43), addr(5)
	amount := new(big.Int).Lsh(big.NewInt(1), 198)
	leaf := crypto.Keccak256Hash(protocolio.AddressWord(account), protocolio.AddressWord(token), protocolio.Word(amount))
	sibling := common.Hash{255, 6}
	root := crypto.Keccak256Hash(leaf[:], sibling[:])
	if bytes.Compare(leaf[:], sibling[:]) > 0 {
		root = crypto.Keccak256Hash(sibling[:], leaf[:])
	}
	for _, raw := range []string{sibling.Hex(), strings.ToUpper(sibling.Hex())} {
		var dst common.Hash
		if err := fillVerifiedProof(account, token, amount, []string{raw}, dst[:], root, nil); err != nil || dst != sibling {
			t.Fatalf("proof %q: %s %v", raw, dst, err)
		}
	}
	for _, raw := range []string{sibling.Hex()[2:], "0x00", "0xg" + sibling.Hex()[3:]} {
		var dst common.Hash
		if err := fillVerifiedProof(account, token, amount, []string{raw}, dst[:], root, nil); err == nil {
			t.Fatalf("accepted malformed proof %q", raw)
		}
	}
	for _, invalid := range []*big.Int{nil, new(big.Int).Neg(amount), new(big.Int).Lsh(big.NewInt(1), 256)} {
		if VerifyProof(account, token, invalid, nil, leaf) {
			t.Fatalf("invalid uint256 verified: %v", invalid)
		}
	}
	if !VerifyProof(account, token, amount, nil, leaf) || VerifyProof(token, account, amount, nil, leaf) {
		t.Fatal("empty-proof verification did not use the account and token from this claim")
	}
}

func TestFixedGettersMatchBinding(t *testing.T) {
	contract := binding.NewMerklDistributor()
	for n := range 6*32 + 1 {
		data := bytes.Repeat([]byte{0xaa}, n)
		root, rootErr := contract.UnpackGetMerkleRoot(data)
		if getterWords(data, 1) != (rootErr == nil) || (rootErr == nil && root != [32]byte(data[:32])) {
			t.Fatalf("root decoder differs for %d bytes", n)
		}
		claimed, claimedErr := contract.UnpackClaimed(data)
		if getterWords(data, 3) != (claimedErr == nil) || (claimedErr == nil && claimed.Amount.Cmp(new(big.Int).SetBytes(data[:32])) != 0) {
			t.Fatalf("claimed decoder differs for %d bytes", n)
		}
		want, bindingErr := contract.UnpackClaimRecipient(data)
		got, err := getterRecipient(data)
		if got != want || (bindingErr == nil) != (err == nil) {
			t.Fatalf("recipient decoder differs for %d bytes", n)
		}
	}
}

func TestInvalidClaimReservations(t *testing.T) {
	for _, tc := range []struct {
		tokens, caps int
		capacity     int
		size         int
	}{
		{0, 0, 0, 0}, {33, 33, 0, 0}, {1, 2, 0, 452},
		{1, 1, -1, 388}, {1, 1, 65, 2500}, {1, 1, 0, 4},
	} {
		capacities := make([]int, tc.caps)
		for i := range capacities {
			capacities[i] = tc.capacity
		}
		if _, err := newClaimBuffer(addr(1), make([]common.Address, tc.tokens), capacities, tc.size); err == nil {
			t.Fatalf("accepted invalid reservations %+v", tc)
		}
	}
}

func TestCommittedClaimLayout(t *testing.T) {
	account, distributor := addr(1), addr(2)
	method := binding.NewMerklDistributor()
	claim := func(users, tokens []common.Address, amounts []*big.Int, proofs [][][32]byte) []byte {
		return method.PackClaim(users, tokens, amounts, proofs)
	}
	tokens := []common.Address{addr(3), addr(4)}
	users := []common.Address{account, account}
	amounts := []*big.Int{big.NewInt(5), big.NewInt(6)}
	proofs := [][][32]byte{{common.Hash{7}}, nil}
	valid := claim(users, tokens, amounts, proofs)
	action := func(target common.Address, data []byte) recipes.ManagedAction {
		return recipes.ManagedAction{Leaf: recipes.Leaf{Data: data, Target: target}}
	}
	layout, err := claimLayoutOf(action(distributor, valid), account)
	if err != nil || len(layout.tokens) != 2 || len(layout.proofs[0]) != 1 || len(layout.proofs[1]) != 0 {
		t.Fatalf("invalid multi-token layout: %+v, %v", layout, err)
	}
	call := func(target common.Address, data []byte, bindings ...*big.Int) []byte {
		args, err := nestedCallArgs.Pack(target, data, bindings)
		if err != nil {
			t.Fatal(err)
		}
		return append([]byte{recipes.Call}, args...)
	}
	guard := func(steps ...[]byte) []byte {
		args, err := guardedArgs.Pack([][]byte{}, steps, []*big.Int{})
		if err != nil {
			t.Fatal(err)
		}
		return append(bytes.Clone(guardedSelector), args...)
	}
	ref := func(offset int) *big.Int {
		// A literal binding cannot supply one of the authorized runtime words.
		return new(big.Int).Lsh(big.NewInt(int64(offset)), 224)
	}
	deep := valid
	for i := range 9 {
		target := account
		if i == 0 {
			target = distributor
		}
		deep = guard(call(target, deep))
	}
	dirty := bytes.Clone(valid)
	userAt := 4 + int(binary.BigEndian.Uint64(valid[28:36])) + 32
	dirty[userAt] = 1
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"short inner ABI", claimSelector},
		{"mismatched array lengths", claim(users, tokens, amounts, proofs[:1])},
		{"other user", claim([]common.Address{account, addr(99)}, tokens, amounts, proofs)},
		{"oversized reserved proof", claim(users, tokens, amounts, [][][32]byte{make([][32]byte, 65), nil})},
		{"unaligned trailing bytes", append(bytes.Clone(valid), 0xff)},
		{"noncanonical user", dirty},
		{"multiple claims", guard(call(distributor, valid), call(distributor, valid))},
		{"too many wrappers", deep},
		{"truncated wrapper", guardedSelector},
		{"trailing wrapper data", append(guard(call(distributor, valid)), 0x12)},
		{"truncated call", guard([]byte{recipes.Call})},
		{"trailing call data", guard(append(call(distributor, valid), 0x12))},
		{"overlapping bindings", guard(call(distributor, valid, ref(4), ref(4)))},
		{"input token binding", guard(call(distributor, valid, ref(layout.tokenWords[0])))},
		{"input amount binding", guard(call(distributor, valid, ref(layout.amounts[0])))},
		{"input length binding", guard(call(distributor, valid, ref(layout.lengths[0])))},
		{"input proof binding", guard(call(distributor, valid, ref(layout.proofs[0][0])))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := claimLayoutOf(action(account, tc.data), account); err == nil {
				t.Fatal("accepted invalid claim layout")
			}
		})
	}
	for _, data := range [][]byte{nil, {1, 2, 3, 4}, guard(nil, []byte{recipes.Min})} {
		if got, err := claimLayoutOf(action(account, data), account); err != nil || got != nil {
			t.Fatal(got, err)
		}
	}
}

func TestClaimRequirementsPreserveAuthorization(t *testing.T) {
	account, distributor := addr(1), addr(2)
	contract := binding.NewMerklDistributor()
	raw := contract.PackClaim([]common.Address{account}, []common.Address{addr(3)}, []*big.Int{big.NewInt(17)}, [][][32]byte{{}})
	commit := recipes.Arguments("uint256", "bytes32[]", "uint256[][]")
	s := provider.Snapshot{Account: account}
	base, err := claimLayoutOf(recipes.ManagedAction{Leaf: recipes.Leaf{Target: distributor, Data: raw}}, account)
	if err != nil {
		t.Fatal(err)
	}
	word := func(offset int, source uint8) *big.Int {
		v := new(big.Int).Lsh(big.NewInt(int64(offset)), 224)
		return v.Or(v, new(big.Int).Lsh(big.NewInt(int64(source)), 216))
	}
	aliases, err := nestedCallArgs.Pack(distributor, raw, []*big.Int{word(base.tokenWords[0], recipes.Input), word(base.amounts[0], recipes.Input)})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := guardedArgs.Pack([][]byte{}, [][]byte{append([]byte{recipes.Call}, aliases...)}, []*big.Int{new(big.Int)})
	if err != nil {
		t.Fatal(err)
	}
	add, err := recipes.Arguments("uint256", "uint256").Pack(big.NewInt(1), big.NewInt(2))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		data            []byte
		native          int64
		repeat          bool
		bindings        []*big.Int
		wantErr         bool
		actions, values int
	}{
		{"unrelated", []byte{1, 2, 3, 4}, 0, false, nil, false, 0, 0},
		{"malformed", claimSelector, 0, false, nil, true, 0, 0},
		{"native value", raw, 1, false, nil, true, 0, 0},
		{"duplicate claim", raw, 0, true, nil, true, 0, 0},
		{"aliased claim fields", append(bytes.Clone(guardedSelector), guard...), 0, false, nil, true, 0, 0},
		{"binds an ABI header", raw, 0, false, []*big.Int{word(4, recipes.Input)}, true, 0, 0},
		{"result amount", raw, 0, false, []*big.Int{word(base.amounts[0], recipes.Result)}, false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaf := recipes.Leaf{Target: account, Data: tc.data, DataMask: make([]byte, len(tc.data)), Value: big.NewInt(tc.native)}
			leaf.Hash, err = recipes.HashLeaf(leaf)
			if err != nil {
				t.Fatal(err)
			}
			tree := &recipes.Tree{Root: leaf.Hash, Leaves: []recipes.Leaf{leaf}}
			manage, err := commit.Pack(big.NewInt(1), [][32]byte{leaf.Hash}, [][]*big.Int{tc.bindings})
			if err != nil {
				t.Fatal(err)
			}
			r := recipes.Recipe{Steps: [][]byte{append([]byte{recipes.Add}, add...), append([]byte{recipes.Manage}, manage...)}}
			if tc.repeat {
				r.Steps = append(r.Steps, r.Steps[1])
			}
			req, err := (&Automatic{}).RecipeRequirements(s, r, tree)
			if (err != nil) != tc.wantErr || len(req.Actions) != tc.actions || len(req.Values) != tc.values {
				t.Fatal(req, err)
			}
		})
	}
}

func TestInventoryProofCacheKeepsEveryVerification(t *testing.T) {
	account := addr(8)
	rows, root, proofs := rewardInventory(t, account, 8)
	set, err := indexRewards([]wire.MerklEntry{{Chain: wire.MerklChain{ID: 1}, Rewards: rows}}, 1)
	if err != nil || set.pairs == nil {
		t.Fatal("missing proof levels", err)
	}
	amount := big.NewInt(100)
	check := func(t *testing.T, i int) {
		t.Helper()
		token := common.HexToAddress(rows[i].Token.Address)
		raw := append([]string(nil), rows[i].Proofs...)
		dst := make([]byte, len(raw)*32)
		if err := fillVerifiedProof(account, token, amount, raw, dst, root, set.pairs); err != nil {
			t.Fatal(err)
		}
		for j := range raw {
			if common.Hash(dst[32*j:32*j+32]) != proofs[i][j] {
				t.Fatal("cached pair changed proof calldata")
			}
			old := raw[j]
			raw[j] = common.Hash{}.Hex()
			if err := fillVerifiedProof(account, token, amount, raw, dst, root, set.pairs); err == nil {
				t.Fatalf("accepted wrong sibling at level %d", j)
			}
			raw[j] = old
		}
		if err := fillVerifiedProof(account, token, amount, raw, dst, common.Hash{}, set.pairs); err == nil {
			t.Fatal("cached root replaced current root")
		}
		if err := fillVerifiedProof(account, token, amount, raw, dst, root, set.pairs); err != nil {
			t.Fatalf("invalid proof affected later valid claim: %v", err)
		}
	}
	for _, i := range []int{7, 0, 4, 4, 1, 6, 3, 2, 5, 0} {
		check(t, i)
	}
	for i := range rows {
		t.Run(strconv.Itoa(i), func(t *testing.T) { t.Parallel(); check(t, i) })
	}
}
