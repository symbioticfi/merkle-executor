# Recipe fixtures

`curator-infinifi.json` captures the compiler output from
[Curator frontend #923](https://github.com/symbioticfi/curator-frontend/pull/923).
It uses Ethereum `issuerTestDeployments()` and
`issuerTestFacts()`, a USDC vault, the recorded account and adapter, and
`redeemOnly` permissions for `iusd-usdc` and `liusd{1,2,4,6,8,13}w-iusd`.
For each lock, `previewRecipe` compiled a one-step custom `requestRedemption`
with `amount: {live: "max"}`. The iUSD `redeem` leaf fixes the recipient to the
account and masks both the amount and `minAssetsOut`. The standalone
`redemption` template binds `minAssetsOut` to zero by default so the entire
USDC payout can be queued.
The `claims` template produced identical `withdraw` bytes for all six locks
and one `claimRedemption` for iUSD. The fixture keeps each distinct recipe
and hash plus the permission tree. `TestAnvilInfiniFiLiquidLane` exercises
these bytes with a local Graph response and issuer doubles, including a
missing executor role, slashing, reward accrual and partial USDC funding.

`curator-noon-redemption.json` retains the Curator frontend's standalone **Redeem
USN** compiler output and active-root leaves. Its provenance points to the source
fixture and compiler revision. It is test topology, not a signed certificate.
The SDK verifies its commitment, proofs, runtime assembly, the three-instruction
read/approve/redeem shape and empty-balance readiness. The daemon's source-pinned Noon integration executes those same bytes
against the real handler implementation with local account/token/oracle fixtures.

`merkle-tree.json` is copied from the adapters contract test fixture. All 33 stored
leaves and proofs are checked using the Go codec. `core-abi.json` was independently
encoded with Foundry `cast abi-encode`/`cast calldata`; its recipe includes Read,
Add and Call (operation 11), and its hash was obtained with `cast keccak`.
Regenerate it with `python3 internal/recipes/testdata/generate.py`. The vectors
cover opcode-prefixed steps, packed input/result bindings, both call selectors
and the SetRecipe event topic independently of the Go ABI codec.

`anvil/RecipeExecutor.json` vendors the deployment bytecode and ABI from the
current adapters Foundry artifact. `anvil/AccessManager.json` compiles the real OpenZeppelin AccessManager from the
pinned adapters dependency for local forwarding integration tests.
`anvil/Fixture.sol` contains local-only account
and token test doubles. The account fixture verifies leaf hashes, sorted proofs
and executor roles. `anvil/sources-sha256.json` records the relevant source snapshot.
Regenerate these artifacts with `python3 sdk/recipes/testdata/anvil/generate.py`
after rebuilding adapters; the local fixtures require cached Solidity 0.8.39 and Foundry.

Run the independent local chain tests with:

```sh
make integration
```

The tests launch ephemeral loopback Anvil nodes, discover a committed recipe,
assemble permissions, simulate and execute twice, check balances and allowance
reset behavior, and verify Call and zero-gated runtime slots. Packed-value tests
exercise the maximum `uint216` literal and full `uint256` inputs, numerical
results and bound writes. The service test covers plan/send/restart. These tests
use no external RPC endpoint or live signing credentials.
