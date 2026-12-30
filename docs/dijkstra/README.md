# Dijkstra transactions

Apollo keeps Conway as the default target era. Select Dijkstra before adding
transaction operations:

```go
builder, err := apollo.New(chainContext).
    SetTargetEra(apollo.EraDijkstra).
    AddPayment(payment).
    SetMaxFee(1_000_000).
    Complete()
if err != nil {
    return err
}
tx := builder.GetDijkstraTx()
```

Dijkstra builds require protocol major version 12 or newer, read from the
provider's protocol parameters (Blockfrost `protocol_major_ver`, Ogmios
`version.major`, UTxO RPC `protocol_version.major`). `GetTx()` retains
its Conway type and returns nil for Dijkstra builds. Use `GetDijkstraTx()` for
the Dijkstra transaction and `GetTxCbor()` for its encoded three-component
envelope. `Sign`, fee estimation, evaluation requests, and `Submit` use the
selected transaction encoding.

The builder currently supports direct account deposits, current and starting
account balance intervals, Dijkstra proposal procedures, guards, and Plutus V4
scripts.

## Plutus V4

A Dijkstra transaction can supply a Plutus V4 script in either of two ways.
Attach it to the witness set (key 8) with `AttachScript`, or publish it as a
reference script with `PayToAddressWithReferenceScript` or
`PayToContractWithReferenceScript` (including
`PayToContractWithV4ReferenceScript`) and consume it with
`AddReferenceInput`. Apply parameters first with `ApplyParamsToScript`. Every
V4 method returns or records `ErrPlutusV4RequiresDijkstra` unless
`SetTargetEra(EraDijkstra)` was called first.
A V4 script can lock spent UTxOs (`CollectFrom`) and guard
the transaction (`AddGuard`). The script integrity hash uses the provider's
`PlutusV4` cost model (Ogmios `plutus:v4`, Blockfrost `PlutusV4`, UTxO RPC
`plutus_v4`). When loading a V4 validator from a CIP-57 `plutus.json`, see
[Plutus blueprint (`CIP-57`)](../blueprint/README.md) for `V4()`,
`ScriptRef()`, `GuardCredential()`, and `"guard"` redeemer encoding.

## Withdrawals and governance

`AddWithdrawal` accepts any amount up to the account balance (CIP-159 partial
withdrawals) and does not require the account to delegate to a DRep (CIP-181).
The ledger allows a partial withdrawal only when the transaction uses no Plutus
V1, V2 or V3 script. With one, each withdrawal must be zero or the full account
balance; Apollo does not know the balance, so it does not check this.
`AddDijkstraProposal` takes a `dijkstra.DijkstraProposalProcedure`, whose
`DijkstraParameterChangeGovAction` can update parameters introduced by the
era, such as the CIP-50 `MaxPledgeLeverage`. Proposal deposits are included in
coin selection.

## Signing loaded transactions

`LoadTxCbor` decodes a Conway or Dijkstra transaction, rejecting malformed
input and trailing bytes. Signing a loaded transaction keeps its original body
bytes, so the witness signs the existing transaction hash, and `GetTxCbor`
returns the transaction with the new witness.

## Guards

Dijkstra replaces required signers (body field 14) with guards: credentials
that must authorise the transaction. `AddRequiredSigner` still works and adds
a key-hash guard. `AddGuard` adds a key-hash or script credential:

```go
builder = builder.
    AttachScript(guardScript).
    AddGuard(scriptCredential, &redeemer, nil) // nil ExUnits: evaluate
```

A key-hash guard takes no redeemer and adds a signature to the fee estimate.
A Plutus guard script takes a redeemer and runs under the guarding purpose
(redeemer tag 6); pass nil for a native-script guard. Supply the script with
`AttachScript` or a reference input. Guards are encoded after required
signers in the order they are added, without duplicates, and a guarding
redeemer's index is its credential's position in that list.

`AddRequiredTopLevelGuard` fills body field 24, which asserts that the
transaction's guards include a credential. The credential must also be added
with `AddGuard` or `AddRequiredSigner`; `Complete` reports an error otherwise.
A key-hash or native-script entry takes a nil datum and a Plutus entry
requires one.

Guarding redeemers need an evaluator that reports the guarding purpose.
Ogmios and Blockfrost parse it, and so does UTxO RPC when the server answers
on `utxorpc.v1`. The older UTxO RPC versions have no guarding purpose, so
against a server without v1 `Complete` fails with a missing guarding-redeemer
budget unless execution units are supplied and estimation is disabled.

## Reference-script fees

Dijkstra makes the reference-script tier stride and multiplier protocol
parameters instead of Conway's fixed 25,600-byte stride and 1.2 multiplier.
A Dijkstra build that consumes reference scripts therefore requires the
provider to report both values (`MinFeeReferenceScriptsRange` and
`MinFeeReferenceScriptsMultiplierRational`); `Complete` returns an error
rather than pricing the transaction against Conway's constants. Ogmios reports
them through `minFeeReferenceScripts` and UTxO RPC through
`ref_script_cost_stride` and `ref_script_cost_multiplier` on `utxorpc.v1`.
Blockfrost and UTxO RPC servers without v1 do not, so Dijkstra builds that use
reference scripts fail clearly on those providers. When the provider reports `MaximumReferenceScriptsSize`, a
Dijkstra build that exceeds it is rejected before submission. Conway builds
keep the fixed Conway defaults.

## Conformance

`dijkstra_golden_test.go` checks Apollo against the golden files cardano-ledger
publishes for Dijkstra, copied into `testdata/cardano-ledger`. Apollo decodes
the ledger's example transaction and preserves its bytes, signs it without
changing its body, and computes the transaction ID and the ledger's
block-body hash from those bytes. Guards, direct deposits, account balance
intervals, the current treasury value and Plutus V4 scripts are also encoded
again from their decoded values and match the ledger's encoding, apart from
map entry order. The other fields are checked for decoding and byte
preservation only: gouroboros encodes certificates and proposal procedures
without the set tag (258) the example uses, which the ledger accepts because
the tag is optional. Execution-unit and
reference-script fees at the golden protocol parameters match the ledger
formulas exactly. A transaction that fails to decode is rejected rather than
loaded as another era.

## Not yet implemented

Nested transactions (CIP-118) are out of scope. Native-asset withdrawals and
whitelist-adjustment certificates belong to CIP-159's second phase, which the
ledger defers to an era after Dijkstra: the Dijkstra CDDL in cardano-ledger
defines withdrawals as lovelace only and has no whitelist certificate.

See [transaction construction](../../apollo.go) and the
[Dijkstra transaction tests](../../dijkstra_tx_test.go) for the current API
and executable examples.
