# Transaction lifecycle in RAM

The executor and vault-solver's Merkle integrations use `sdk/transaction.Manager`.
Native vault-solver integrations retain their existing engine and behavior.
Each Merkle process supplies its signer,
RPC backend, YAML configuration and logger, then explicitly calls `Initialize`
and runs `Start`. Each solver process is configured with its own signer; this is
trusted deployment configuration, not a runtime restriction. Constructors start
no workers. All transaction state stays in RAM.

Solvers and providers discover and prioritize orders or claims. The manager
receives the chosen destination and calldata through `Send` or `SendAsync`.
Requests may carry a business deadline, a stricter fee ceiling and an
obsolescence check. Results contain signed hashes, an error and, only after
canonical confirmation, a receipt. `Included`, `Reverted` and `Uncertain` derive
facts from that evidence; an error alone never proves a signed call did not land.

Recipe keepers use `manager.Sender(name)`, a `Submit`/`Poll`/`Busy` view of the
same worker. The keeper retains its immutable plan while the sender ticket is
busy. A canonical receipt authorizes settlement; a canonical revert halts the
selected recipe members. If an older owned call wins the same nonce, the newer
plan is discarded without settlement and must be freshly prepared.

## Signing and fees

Before each signature, the manager checks the business deadline, optional
obsolescence callback, current nonce, gas estimate and sending-endpoint balance.
Funding must cover the final maximum gas cost. The signer must preserve the
exact unsigned payload and configured identity. Every signed original and
replacement is recorded before broadcast, including ambiguous and rejected
responses. Failures after signing never erase that identity.

`Config.MaxGas` defaults to 16,777,216 and is also bounded by the fresh block gas
limit. Hosts give the same budget to planning and signing. Fees use recent market
tips and a cap of twice the base fee plus tip, bounded by `MaxFeeGwei` and any
stricter request cap. `MaxFeePerGas` exposes the default pricing for solver economics.
A request can set `FeeHistoryPolicy` to select a lookback window and reward
percentile. The policy takes the lower median of the per-block rewards, with a
1 wei minimum and the configured maximum initial tip. It uses the history's
next-block base fee when calculating the initial fee cap.
An opted-in request can use an access list when the host backend verifies that
it preserves execution at a lower gas cost. The probe is bounded and runs beside
plain gas estimation. A request can also provide a single-block bundle target
for a host-configured broadcaster. After recording the signed identity, the
manager submits identical signed bytes through the primary and optional bundle
paths in parallel. A relay acknowledgment never substitutes for canonical
receipt confirmation.

A request can set `ConfirmAtInclusion` when its deadline requires replying in
the block that mined it. The manager rechecks the canonical inclusion block
and receipt using depth zero. Other requests use the configured descendant
depth. Identical signed transactions use their first owner's policy.
Replacements use `ReplacementInterval` as their normal cadence and wait for
chain-head progress. Both fee fields increase by at least 12.5% over accepted
fees, with fresh gas and funding checks. Rejected candidates do not raise the
accepted fee floor. Exact rebroadcasts preserve signed bytes. Successful submissions
are replayed at the replacement cadence; ambiguous or failed responses use a
five-second retry interval, capped by the replacement interval and checked at each poll.

## Ownership and receipts

One worker owns one unresolved nonce and its signed variants. The caller's
operation deadline bounds the first signature; the request's business deadline
bounds later signing. Request expiry or obsolescence returns an uncertain result
while retaining signed attempts. A freshly validated direct request can replace
that nonce. A keeper ticket instead stays busy and observes its signed work
through expiry, without further signing.

Receipt polling rotates through retained hashes, interleaving recent attempts.
A failed lookup does not prevent checking the remaining hashes. Receipt sweeps
have a separate deadline from the mined-nonce check and any relay attempt.
Receipt evidence
must match the owned hash,
canonical inclusion block, ancestry and configured confirmation depth, including
for reverts. Missing or reorganized receipts and foreign nonce advancement do
not prove execution. A winning older attempt is never credited to a newer
request. The manager retains at most 256 signed variants at one unresolved nonce
and stops signing at that bound rather than evicting identities.

`PollInterval` defaults to two seconds, `ReplacementInterval` to 30 seconds and
`ShutdownTimeout` to one minute. Shutdown stops admission and drains signed work
within that bound before the host closes RPC dependencies. Hosts own metric
registration and tracing. Optional SDK counters record request
outcomes, broadcasts and canonical gas/fees, with gauges for in-flight work and
unresolved nonce ownership. Canonical costs are recorded even when the original
caller has returned. There are no observer callbacks or background telemetry
workers. A late inclusion may still have no integration-specific fill metric.

Restart loses hashes, order identities and reservations while external work may
continue. Settle external work before restarting or upgrading. There is no
serialization or restart recovery.

The transaction history has three distinct stages: the original `sdk/txengine`
used congestion-aware pricing and automatic replacements; the RAM rewrite at
`8629423` used exact rebroadcasts; the current manager supports automatic bounded
replacements again. Its replacement policy is deliberately simpler than the
original block-congestion policy.

Metrics are opt-in: the host calls `transaction.NewMetrics` with its Prometheus
registerer, assigns `Manager.Metrics` before starting the worker, and owns the HTTP
endpoint. This daemon prefixes the six neutral transaction metric families with
`merkle_executor_`; vault-solver's Merkle hosts use `solver_bot_merkle_`. Request
counters count admitted work; broadcast acceptance is not evidence of inclusion.
