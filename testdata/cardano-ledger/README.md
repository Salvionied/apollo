# cardano-ledger golden files

Copied unchanged from IntersectMBO/cardano-ledger at revision
`ee2f709102d1aeab90997d2fb402e2cfbcbba91b`, which includes the last change to
these files (`9120f4adc8`, 2026-12-18):

| File here | Source path |
| --- | --- |
| `dijkstra-tx.cbor` | `eras/dijkstra/impl/golden/tx.cbor` |
| `dijkstra-hashtx.hex` | `eras/dijkstra/impl/golden/hashtx.hex` |
| `dijkstra-pparams.json` | `eras/dijkstra/impl/golden/pparams.json` |

`dijkstra-tx.cbor` is the ledger's example Dijkstra transaction
(`exampleDijkstraTx`) in the three-component mempool form. `dijkstra-hashtx.hex`
is `hashAnnotated` of that transaction, which hashes its four-component
block-body form `[body, witnesses, auxiliary data, is_valid]`; it is not the
transaction ID, which is the hash of the body bytes. `dijkstra-pparams.json` is
the example Dijkstra protocol parameters in the cardano-cli JSON form.

The ledger ships no fee or UTxO set for the example transaction.
`dijkstra_golden_test.go` derives the expected values from the ledger
formulas.
