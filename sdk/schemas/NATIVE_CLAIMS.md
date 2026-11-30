# Native claim ABI subset

`abi/NativeClaims.json` is a manually selected consumer ABI, not a complete issuer
interface or deployment catalogue. `hack/generate-bindings.sh` generates
`bindings/nativeclaims/NativeClaims.go` with go-ethereum 1.17.10 `abigen --v2`.
The selected JSON SHA-256 is
`b43386b242d323421a0fbd2b13b07207bd99e9c2d3c4b894c3caac95cd9a7939`.

## Sources

The following source interfaces establish the supported ABI:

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

- Mellow's verified Ethereum [RedeemQueue implementation](https://eth.blockscout.com/address/0x000000000c139266BA06170Ed1DeacA6d11903c1?tab=contract)
  supplies `requestsOf(address,uint256,uint256)` and `claim(address,uint32[])`.
  For proUSDneutr the receiver and one-element array are committed. The keeper
  supplies a timestamp only when that owned request reports `isClaimable`.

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
