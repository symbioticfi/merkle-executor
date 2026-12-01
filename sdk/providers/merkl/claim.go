package merkl

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	binding "github.com/symbioticfi/merkle-executor/sdk/bindings/merkldistributor"
)

var claimSelector = binding.NewMerklDistributor().GetABI().Methods["claim"].ID

// The claim ABI has four dynamic arrays. The committed template reserves a
// fixed number of proof words per token, even when the actual proof is shorter.
type claimBuffer struct {
	data, amounts, proofs []byte
}

func newClaimBuffer(account common.Address, tokens []common.Address, capacities []int, size int) (claimBuffer, error) {
	count := len(tokens)
	if count < 1 || count > 32 || len(capacities) != count {
		return claimBuffer{}, errors.New("Merkl claim requires matching bounded token and proof arrays")
	}
	arrayBytes := 32 * (1 + count)
	want := 4 + 4*32 + 4*arrayBytes
	for _, cap := range capacities {
		if cap < 0 || cap > 64 {
			return claimBuffer{}, errors.New("Merkl proof capacity outside 0..64")
		}
		want += 32 * (1 + cap)
	}
	if want != size {
		return claimBuffer{}, errors.New("Merkl claim does not fit approved calldataBytes layout")
	}
	data := make([]byte, size)
	copy(data, claimSelector)
	args := data[4:]
	var arrays [4][]byte
	for i := range arrays {
		start := 4*32 + i*arrayBytes
		putClaimWord(args[i*32:], uint64(start))
		putClaimWord(args[start:], uint64(count))
		arrays[i] = args[start+32:]
	}
	proofStart := 32 * count // relative to the first offset in the bytes32[][] array
	for i, token := range tokens {
		offset := i * 32
		copy(arrays[0][offset+12:], account[:])
		copy(arrays[1][offset+12:], token[:])
		putClaimWord(arrays[3][offset:], uint64(proofStart))
		proofStart += 32 * (1 + capacities[i])
	}
	return claimBuffer{data: data, amounts: arrays[2], proofs: arrays[3]}, nil
}

func putClaimWord(word []byte, value uint64) {
	binary.BigEndian.PutUint64(word[24:32], value)
}

func (c claimBuffer) fill(index int, amount *big.Int, proofLength int) []byte {
	offset := index * 32
	amount.FillBytes(c.amounts[offset : offset+32])
	start := int(binary.BigEndian.Uint64(c.proofs[offset+24 : offset+32]))
	putClaimWord(c.proofs[start:], uint64(proofLength))
	return c.proofs[start+32 : start+32+32*proofLength]
}

// These three getters have fixed-size outputs. Like the generated ABI decoder,
// accept trailing whole words and read the low 20 bytes of an address word.
func getterWords(data []byte, count int) bool {
	return len(data) >= 32*count && len(data)%32 == 0
}

func getterRecipient(data []byte) (common.Address, error) {
	if !getterWords(data, 1) {
		return common.Address{}, errors.New("invalid address getter")
	}
	return common.Address(data[12:32]), nil
}

// Each proof needs just one Keccak state and one scratch buffer. All levels
// hash ordered pairs, including repeated hashes and the empty-proof leaf case.
type proofHasher struct {
	state crypto.KeccakState
	input [96]byte
	hash  common.Hash
}

var proofHashers = sync.Pool{New: func() any { return &proofHasher{state: crypto.NewKeccakState()} }}

func startProof(user, token common.Address, amount *big.Int) *proofHasher {
	p := proofHashers.Get().(*proofHasher)
	// add() uses the whole first 64 bytes as scratch, including the ABI padding.
	clear(p.input[:64])
	copy(p.input[12:32], user[:])
	copy(p.input[44:64], token[:])
	amount.FillBytes(p.input[64:96])
	p.digest(p.input[:])
	return p
}

// Keep at most one sorted pair per tree level for this inventory. Siblings
// near each other in an API response commonly share ancestors; an unrelated
// proof just replaces the previous pair. Root comparison still runs per claim.
type proofPair struct {
	left, right, digest common.Hash
	valid               bool
}
type proofCache struct {
	mu     sync.Mutex
	levels []proofPair
}

func (p *proofHasher) add(sibling []byte, pair *proofPair) {
	left, right := p.hash[:], sibling
	if bytes.Compare(left, right) > 0 {
		left, right = right, left
	}
	if pair != nil {
		if pair.valid && pair.left == common.Hash(left) && pair.right == common.Hash(right) {
			p.hash = pair.digest
			return
		}
		pair.left, pair.right = common.Hash(left), common.Hash(right)
	}
	copy(p.input[:32], left)
	copy(p.input[32:64], right)
	p.digest(p.input[:64])
	if pair != nil {
		pair.digest, pair.valid = p.hash, true
	}
}

func (p *proofHasher) digest(data []byte) {
	p.state.Reset()
	_, _ = p.state.Write(data)
	_, _ = p.state.Read(p.hash[:])
}

// VerifyProof mirrors Merkl's single keccak256(abi.encode(user,token,amount)) leaf and sorted pairs.
func VerifyProof(user, token common.Address, amount *big.Int, proof [][32]byte, root common.Hash) bool {
	if amount == nil || amount.Sign() < 0 || amount.BitLen() > 256 {
		return false
	}
	p := startProof(user, token, amount)
	defer proofHashers.Put(p)
	for i := range proof {
		p.add(proof[i][:], nil)
	}
	return p.hash == root
}

// Verify while writing API proof words into the final reserved calldata. The
// buffer belongs to this preparation and is discarded on any decoding error.
func fillVerifiedProof(user, token common.Address, amount *big.Int, raw []string, dst []byte, root common.Hash, cache *proofCache) error {
	p := startProof(user, token, amount)
	defer proofHashers.Put(p)
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
	}
	for i, s := range raw {
		if len(s) != 66 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
			return errors.New("expected bytes32 hex")
		}
		word := dst[32*i : 32*(i+1)]
		if _, err := hex.Decode(word, []byte(s[2:])); err != nil {
			return errors.New("expected bytes32 hex")
		}
		var pair *proofPair
		if cache != nil && i < len(cache.levels) {
			pair = &cache.levels[i]
		}
		p.add(word, pair)
	}
	if p.hash != root {
		return errors.New("Merkl proof does not match effective on-chain root")
	}
	return nil
}
