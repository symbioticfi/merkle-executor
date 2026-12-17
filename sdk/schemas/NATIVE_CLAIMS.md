# Native claim ABI subset

`abi/NativeClaims.json` is a manually selected consumer ABI, not a complete issuer
interface or deployment catalogue. `hack/generate-bindings.sh` generates
`bindings/nativeclaims/NativeClaims.go` with go-ethereum 1.17.11 `abigen --v2`.
The selected JSON SHA-256 is
`993e6575bc806806cb46eb9a7542b2389a7c39ff7d9553757b2521b4f8513f98`.

## Sources

The following source interfaces were checked on 2026-11-08:

- Adapters [`9fb87aaed7f3dc890f41789c3595b67e5de9ffc3`](https://github.com/symbioticfi/adapters/tree/9fb87aaed7f3dc890f41789c3595b67e5de9ffc3):
  `src/interfaces/ll-adapter/noon/INoonWithdrawalHandler.sol` supplies
  `claimWithdrawal(uint256)`, `getUserNextRequestId(address)`,
  `getWithdrawalRequest(address,uint256)` and `withdrawPeriod()`.
  The withdrawal tuple is `(uint256 amount,uint256 timestamp,bool claimed)`.
- The same adapters revision's Pareto interfaces under
  `src/interfaces/ll-adapter/pareto/`: `IParetoClaimState.sol`, `IParetoCDO.sol`,
  `IParetoCreditVault.sol`, `IParetoDepositQueue.sol` and
  `IParetoWithdrawalQueue.sol` supply the owner-ledger, strategy, epoch, price,
  pending and prefunding getters, plus direct and epoch withdrawal claims.
- The `claimDepositRequest(uint256)` queue selector and the matching authoring
  call signatures are recorded in the frontend's
  [`src/shared/abis/protocols/rwa.ts`](https://github.com/symbioticfi/curator-frontend/blob/da1febeaca05b42494cc814d7fb9cc8d6933b488/src/shared/abis/protocols/rwa.ts)
  at `da1febeaca05b42494cc814d7fb9cc8d6933b488`. This is a consumer signature
  declaration, not a full Pareto implementation ABI.
- OpenEden HYBOND
  [`contracts/extension/Express.sol`](https://github.com/OpenEdenHQ/openeden.hybond.audit/blob/db60d6741d9e92ff2793616f178fcea58d0333f7/contracts/extension/Express.sol)
  at `db60d6741d9e92ff2793616f178fcea58d0333f7` supplies
  `claimDepositEscrow(address,address)`, `depositEscrowBalance(address,address)`,
  `claimRedeemEscrow(address)` and `redeemEscrowBalance(address)`.
- Centrifuge protocol
  [`72a8acfdbb2510da72aba6045c054f6b9a8afe7e`](https://github.com/centrifuge/protocol/tree/72a8acfdbb2510da72aba6045c054f6b9a8afe7e):
  `src/misc/interfaces/IERC7540.sol` supplies claimable deposit/redeem and
  cancellation getters and the two cancellation claim methods.
  `src/misc/interfaces/IERC7575.sol` supplies the four `max*` getters,
  two-argument `deposit`/`mint` and three-argument `withdraw`/`redeem`.
  Cancellation claim return values follow this implementation's uint256-returning
  interface; the provider does not decode native claim return data.

## InfiniFi on Ethereum

`abi/InfiniFi.json` is a separate consumer subset generated into
`bindings/infinifi` by the same script. Its SHA-256 is
`21f85863d9dffac12ec1a4c30cf0f9e5c6e841198ee398c4b8ad288598703ef6`.
The following sources were checked on 2026-12-15.

- [Gateway proxy](https://eth.blockscout.com/address/0x3f04b65Ddbd87f9CE0A2e7Eb24d80e7fb87625b5)
  and [Gateway V4](https://eth.blockscout.com/address/0x750136aC021a7149F0EE38141d0bA920Cca1fC5D?tab=contract)
  supply `getAddress`, `startUnwinding`, `withdraw(uint256)`, `redeem` and
  `claimRedemption()`. The caller-only withdrawal overload is the supported one.
- [UnwindingModule](https://eth.blockscout.com/address/0x7092A43aE5407666C78dBEA657a1891f42b3dFcc?tab=contract)
  supplies `positions` and `balanceOf`. The [locking controller](https://eth.blockscout.com/address/0x1d95cC100D6Cd9C7BbDbD7Cb328d99b3D6037fF7?tab=contract)
  holds the immutable module address.
- [RedeemController](https://eth.blockscout.com/address/0xCb1747E89a43DEdcF4A2b831a0D94859EFeC7601?tab=contract)
  exposes `userPendingClaims` from the redemption pool. The
  [protocol source](https://github.com/InfiniFi-Labs/infinifi-protocol/tree/6a950609b82f12fed27c63fcb6fec5430ea7e80d/src)
  documents epoch, reward, loss and partial funding accounting.
- [Discovery and configuration](../../docs/PROVIDERS.md#infinifi-liquid-lane-on-ethereum)
  use the `InfinifiAccount` and `InfinifiUnwind` entities from
  `merkle-subgraph/schema.infinifi.graphql` and `subgraph.infinifi.yaml`.
  Only timestamps and bucket lengths come from this index.

## Deliberate limits and evidence

- [Provider behavior and supported claim shapes](../../docs/PROVIDERS.md#native-issuer-claims)
  describe how this subset is used. Nested and multi-action native claim discovery
  are unsupported.
- The amount-based async claim subset uses aggregate request ID zero and the
  two-argument deposit/mint entry points. It does not enumerate arbitrary
  ERC-7540 request IDs or support three-argument deposit/mint claims.
- There is no deployment catalogue, restart cursor or persisted discovery state.
- These source pins establish the selected interface shapes. Local unit and
  Anvil tests do not establish current proxy implementations, hosted availability,
  live signing, deployed permissions or successful issuer settlement.
