# UTxO RPC

```go
import "github.com/Salvionied/apollo/v2/backend/utxorpc"

ctx := utxorpc.NewUtxoRpcChainContext(
    "https://your-utxorpc-endpoint",
    1,              // network ID
    map[string]string{
        // optional headers, e.g. API keys
    },
)
```

The backend prefers `utxorpc.v1`, then `utxorpc.v1beta`, then
`utxorpc.v1alpha`. Each is an independent connect service (the request path
comes from the protobuf package), so the first call moves to the next version
only while the server reports the current one `UNIMPLEMENTED`, and the context
remembers the version that answered. Any other error is returned without
trying another version. Construction is unchanged.

Only v1 carries the Dijkstra fields. Against a server that answers on v1beta
or v1alpha, the guarding redeemer purpose and the reference-script tier
parameters are unavailable; see [Dijkstra](#dijkstra). The v1 types come from
go-codegen v0.20.0-dev.1, a pre-release, so they may change before a tagged
release.

## Capabilities

UTxO RPC does **not** report:

- `CapabilityEvaluateTxAdditionalUtxos`
- `CapabilityScriptCbor`

Genesis parameters come from `ReadGenesis`. A server that implements it in
none of the three versions returns an error matching
`backend.ErrUnsupported`. `ReadGenesis` starts with the version negotiated
for other calls and then tries the others, since a server may add it to only
one. The
slot length must be a whole number of seconds, because
`GenesisParameters.SlotLength` holds seconds, and the active slots coefficient
must lie in (0, 1].

The current epoch comes from `ReadEraSummary`, the tip slot, and the genesis
epoch length: the start epoch of the era containing the tip plus the whole
epochs since its start slot. `ReadEraSummary` tries the versions the same way
as `ReadGenesis`, and a server that implements it in none of them returns an
error matching `backend.ErrUnsupported`. A summary
with no eras, overlapping eras, or no era containing the tip is rejected, as is
a tip inside a Byron era, whose epoch length differs from the genesis one.

Protocol and genesis parameters and the era summary are cached for five
minutes per context.

Do not pass additional UTxOs into evaluation. Apollo already omits them when
the capability is absent, so script transactions evaluate against the
provider's own chain view.

Cardano `EvalTx` errors are surfaced as `utxorpc.EvaluationError` rather than
dropped. Redeemer purpose encoding is validated against the transaction's
redeemers, which are read from a Conway or Dijkstra transaction.

## Dijkstra

A v1 server reports:

- the guarding redeemer purpose in `EvalTx`, so guard scripts get execution
  budgets;
- `ref_script_cost_stride` and `ref_script_cost_multiplier` in `ReadParams`,
  as `MinFeeReferenceScriptsRange` and
  `MinFeeReferenceScriptsMultiplierRational`, so Dijkstra builds that consume
  reference scripts can be priced. A response with only one of the two is
  rejected;
- `max_ref_script_size_per_tx`, as `MaximumReferenceScriptsSize`.

Dolos and Dingo do not serve v1 yet, so against them these remain
unavailable.
