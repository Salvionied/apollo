### Changed (detailed notes)

- gouroboros is updated to v0.230.1 and plutigo to v0.13.6.
- Dijkstra handling is checked against the cardano-ledger golden transaction
  and protocol parameters; see the Conformance section of the Dijkstra guide.
- `backend/utxorpc` prefers `utxorpc.v1` and falls back to v1beta and then
  v1alpha only while the server reports a version `UNIMPLEMENTED`. On v1 it
  reads the Dijkstra guarding redeemer purpose from `EvalTx` and the
  reference-script tier stride, multiplier and per-transaction size limit
  from `ReadParams`. `EvaluateTx` now reads a Dijkstra transaction's
  redeemers, where it previously failed to decode one with a guarding
  redeemer. This requires go-codegen v0.20.0-dev.1, a pre-release.

### Fixed (detailed notes)

- The execution-unit fee is computed over exact rationals, as the ledger
  computes it. Float arithmetic charged one lovelace too much whenever the
  exact fee was a whole number. `ProtocolParameters` gains `PriceMemRational`
  and `PriceStepRational`, set by the Ogmios, Koios, UTxO RPC and ouroboros
  backends, and `ExecutionPricesRational`, which falls back to the shortest
  decimal form of `PriceMem` and `PriceStep`.

## [2.3.0] - 2026-12-25

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.3.0)

### Added

- `Explain` returns a `BuildReport` for the transaction `Complete` built: its
  preselected, selected, and final inputs, requested and minimum-UTxO-adjusted
  outputs, change, fee components including change absorbed into the fee,
  balance components, collateral, and redeemer mappings. Building the report
  does not change construction.
- `NativeScriptFromJSON` parses a native script from the cardano-cli
  simple-script JSON form (`sig`, `all`, `any`, `atLeast`, `after`, `before`).
  It is the parser the Koios backend already used for reference scripts, which
  still verifies the result against the hash Koios reports.
- `RandomImproveSelector`, an adaptation of the CIP-0002 Random-Improve coin
  selection with a seeded, reproducible order and a `MaxInputs` limit
  (`DefaultRandomImproveMaxInputs` from `NewRandomImproveSelector`), and
  `RandomImproveThenLargestFirstSelector`, which falls back to Largest-First
  when Random-Improve cannot cover the target. MACS remains the default.
- `ErrInsufficientUtxos`. Every in-tree selector returns an error matching it
  when the pool cannot cover the target; the message is unchanged.
- `backend/utxorpc` serves genesis parameters through `ReadGenesis` and now
  reports `CapabilityGenesisParams`. A server that does not implement
  `ReadGenesis` returns an error matching `backend.ErrUnsupported`, as before.
- `backend/utxorpc` computes the current epoch from `ReadEraSummary`, the tip,
  and the genesis epoch length, and now reports `CapabilityCurrentEpoch`. A
  server that does not implement `ReadEraSummary` returns an error matching
  `backend.ErrUnsupported`.
- `backend/ouroboros`: a chain backend that talks to a cardano-node directly
  over the node-to-client mini-protocols, through its UNIX socket or a TCP
  socket. It serves every query except script lookup by hash, which the node
  does not offer, and reconnects after the node closes or the connection
  fails. `EvaluateTx` runs scripts in-process with `backend/localeval`, and
  protocol and genesis parameters are cached for five minutes.
- `backend/ogmios` reuses WebSocket connections between queries instead of
  dialing one per query. `Config.OgmiosMaxIdleConns` (default 4, negative to
  disable) and `Config.OgmiosIdleTimeout` (default 30 seconds) tune it, and
  `OgmiosChainContext.CloseIdleConnections` closes idle connections. This
  requires ogmigo v6.2.2.
- `backend/localeval`: in-process Plutus script evaluation. `Evaluate` runs
  with no chain access, given the transaction, its resolved UTxOs, protocol
  parameters and a `SlotConfig`. `NewLocalEvalChainContext` wraps any
  `ChainContext` to report and serve `EvaluateTx` and
  `EvaluateTxAdditionalUtxos` locally. Tests check its results against
  cardano-cli's evaluator.
- `ApplyParamsToScript` applies Plutus data parameters to a parameterized
  Plutus V1, V2, V3, or V4 script, such as an Aiken blueprint's `compiledCode`.
- `PayToContractWithV4ReferenceScript` pays to a script address with an inline
  datum and a Plutus V4 reference script.
- `omitempty` drops an empty field from a Map, and from the end of a
  `DefList` or `IndefList`. Empty follows `encoding/json` semantics — false,
  numeric zero, nil pointer or interface, and zero-length string, array, slice
  or map — and a type may override it by implementing `IsZero() bool`. A
  non-nil pointer stays present when the pointed-to value is zero. Omitting
  an empty list field that is followed by a present field is an error,
  because a positional list cannot represent a hole. A missing trailing field
  and an absent optional map key decode as zero.
- `plutusType:"Address"` encodes `common.Address` as Plutus data. Payment
  types 0–7 are constructor 0 of a payment credential and a Maybe staking
  credential. Reward types 14 and 15 are constructor 0 or 1 of the 28-byte
  stake hash. Byron addresses are rejected. Pointer components outside
  cardano-ledger's `Ptr` bounds are rejected. `UnmarshalPlutus` decodes
  addresses as testnet unless `WithAddressNetwork` selects mainnet.
- `plutusType:"Maybe"` encodes a pointer as PlutusTx `Maybe`: nil is
  constructor 1, and a value is constructor 0 around the element. Custom
  `PlutusMarshaler` values and `*big.Int` are honored inside `Maybe`. `Just 0`
  is not empty.
- `plutusType:"Either"`, `plutusType:"OutputDatum"`, and
  `plutusType:"Interval"` encode PlutusTx `Either`, `OutputDatum`, and an
  explicit `Interval`.
- `plutusType:"Value"` encodes `plutusencoder.Value` as the Plutus ledger map
  of policy id to asset map, with lovelace under the empty policy id and empty
  asset name. `plutusType:"V4Value"` encodes the Plutus V4 `data.Value`
  constructor (CBOR tag 1401), and decoding on either tag accepts both
  `*data.Map` and `*data.Value`.
- `plutusType:"Credential"`, `plutusType:"TxOutRef"`, and
  `plutusType:"AssetClass"` encode a key or script credential, a transaction
  output reference, and a policy-id/token-name pair.
- `blueprint`: parse and validate CIP-57 `plutus.json` blueprints (`v1`
  through `v4`), encode and decode datums, redeemers, and parameters (including
  Plutus V4 `data.Value` and `"guard"` / `"vote"` / `"propose"` purposes), and
  derive parameterized scripts, `ScriptRef`, spend and reward addresses, guard
  credentials, and policy IDs for transactions.

### Changed

- `github.com/utxorpc/go-sdk` is upgraded to v0.2.0, which adds the
  `ReadGenesis` client the UTxO RPC backend now uses.
- gouroboros 0.215.0 to 0.218.1. Dijkstra witness sets now carry Plutus V4
  scripts in key 8, as the Dijkstra CDDL and cardano-ledger define them.
  `AttachScript` accepts a Plutus V4 script for a Dijkstra build and places it
  there, the script data hash includes the `PlutusV4` cost model for it, and
  blueprint `PrepareGuard` returns a V4 validator as `WitnessScript`. A
  Conway build still gets `ErrPlutusV4RequiresDijkstra`.

### Deprecated

- `ErrPlutusV4WitnessScript` is no longer returned, since a Dijkstra
  transaction can attach Plutus V4 scripts.

### Fixed

- `AddInput`, `AddReferenceInput`, `CollectFrom` and `ConsumeUTxO` no longer
  add an UTxO that was already added as a (reference) input a second time, as
  this produced an invalid transaction.
  `AddInput` and `AddReferenceInput` ignore the repeat. `CollectFrom` attaches
  its redeemer to an existing input, and a second call with a different
  redeemer or execution units makes `Complete` fail. `ConsumeUTxO` returns an
  error if the UTxO was already added, as it cannot be consumed twice.
- `AddLoadedUTxOs`, `AddInputAddress`, and `AddInputAddressFromBech32` no longer
  put the same UTxO into the coin-selection pool more than once, whether it was
  supplied repeatedly or found at an input address. This could cause `Complete`
  to fail due to trying to select the same UTxO twice.
- `AddRequiredSigner`, `AddRequiredSignerPaymentKey`, and
  `AddRequiredSignerStakeKey` ignore a key hash that is already a required
  signer. The repeat produced an invalid Conway transaction, and raised the fee
  for Dijkstra transactions.
- `PayToContract`, `PayToContractWithReferenceScript`, and `AddGuard` store a
  copy of the caller's datum. Changing that datum afterward leaves the stored
  payment and guard redeemer unchanged.
- `backend/ogmios` and `backend/utxorpc` cache protocol parameters for five
  minutes, as the Blockfrost and Koios backends already did; Ogmios caches
  genesis parameters too. Building one transaction reads them many times, and
  each read was a separate request (for Ogmios, over a new WebSocket
  connection). Failed requests and responses that do not decode are not
  cached.
- `backend/blockfrost` reads `system_start` from `/genesis` into
  `GenesisParameters.SystemStart`. Since `v2` it left the field at zero,
  breaking local transaction evaluation (`localeval`) without an explicit slot
  configuration on networks other than well-known ones. Missing or invalid
  values are now rejected.
- `backend/ogmios` rejects a genesis slot length that is missing, not
  positive, or not a whole number of seconds, matching `backend/utxorpc`. It
  previously truncated sub-second lengths and accepted zero or negative ones.
- Cached protocol parameters in `backend/blockfrost` and `backend/cache` are
  fully copied on read. Only cost models were copied before, so a caller that
  modified a returned reference-script price changed the cached value.
- `backend/cache` also caches `MaxTxFee` for its TTL. It passed every call
  through to the wrapped context, which typically re-fetched protocol
  parameters to answer it.

## [2.2.1] - 2026-10-28

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.2.1)

### Fixed

- charge no pool deposit for pool re-registration ([#412](https://github.com/Salvionied/apollo/pull/412))

### Dependencies

- bump github.com/blinklabs-io/gouroboros ([#404](https://github.com/Salvionied/apollo/pull/404))
- bump github.com/blinklabs-io/bursa from 0.19.0 to 0.21.0 ([#406](https://github.com/Salvionied/apollo/pull/406))

## [2.2.0] - 2026-10-24

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.2.0)

### Added

- `backend/koios`: a Koios chain backend built on the current Koios v1 API,
  with `constants.KoiosBaseUrl*` for the public instances. It reports every
  capability, evaluates scripts through the Koios Ogmios proxy, and accepts
  an optional bearer token.
- `ApplyParamsToScript` applies Plutus data parameters to a parameterized
  Plutus V1, V2, or V3 script, such as an Aiken blueprint's `compiledCode`.

### Changed

- **Breaking:** `blockfrost.NewBlockFrostChainContext` uses the base URL as
  given and no longer appends `/api/v0` when the URL does not end with `/v0`.
  This supports Blockfrost-compatible providers that serve the API under
  another path, such as `/api/v1`. Pass the full API base URL, including the
  version path; the `constants.BlockfrostBaseUrl*` values already do.
  Trailing slashes are still removed.

### Fixed

- Pinned inputs (`AddInput`) that cover the payment no longer skip coin
  selection when the change they leave is below min-UTxO. Selection now draws
  enough from the loaded UTxOs to emit that change, instead of folding it into
  the fee or failing with "insufficient funds for asset change min UTxO" when
  the change carries tokens. With nothing else to spend, the remainder still
  becomes fee.

## [2.1.4] - 2026-10-19

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.1.4)

### Dependencies

- bump github.com/blinklabs-io/plutigo from 0.7.2 to 0.8.0 ([#372](https://github.com/Salvionied/apollo/pull/372))
- bump github.com/blinklabs-io/gouroboros from 0.206.1 to 0.209.0 ([#373](https://github.com/Salvionied/apollo/pull/373))
- bump github.com/blinklabs-io/gouroboros from 0.209.0 to 0.213.7 ([#381](https://github.com/Salvionied/apollo/pull/381))
- bump connectrpc.com/connect from 1.21.0 to 1.21.1 ([#380](https://github.com/Salvionied/apollo/pull/380))
- bump github.com/blinklabs-io/bursa from 0.18.0 to 0.19.0 ([#379](https://github.com/Salvionied/apollo/pull/379))

## [2.1.3] - 2026-09-24

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.1.3)

### Dependencies

- bump github.com/blinklabs-io/plutigo from 0.5.0 to 0.5.1 ([#351](https://github.com/Salvionied/apollo/pull/351))
- bump github.com/blinklabs-io/plutigo from 0.5.1 to 0.6.1 ([#355](https://github.com/Salvionied/apollo/pull/355))
- bump connectrpc.com/connect from 1.20.0 to 1.21.0 ([#356](https://github.com/Salvionied/apollo/pull/356))
- bump github.com/blinklabs-io/bursa from 0.16.1-0.20260817190501-1183ee5d009f to 0.18.0 ([#352](https://github.com/Salvionied/apollo/pull/352))
- bump github.com/blinklabs-io/plutigo from 0.7.1 to 0.7.2 ([#360](https://github.com/Salvionied/apollo/pull/360))
- bump github.com/blinklabs-io/gouroboros ([#361](https://github.com/Salvionied/apollo/pull/361))

## [2.1.2] - 2026-09-03

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.1.2)

### Dependencies

- update gouroboros to v0.202.5 ([#350](https://github.com/Salvionied/apollo/pull/350))

## [2.1.1] - 2026-08-26

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.1.1)

### Added

- `SetTransactionBodySetTagPolicy` supports a uniform untagged encoding for
  Conway body inputs, collateral, required signers, and reference inputs while
  preserving Apollo's historical mixed encoding as the default.

## [2.1.0] - 2026-08-23

[All pull requests](https://github.com/Salvionied/apollo/releases/tag/v2.1.0)

### Added

- `plutusType:"Ignore"` skips a struct field entirely, in both directions. It
  takes no options.
- `omitempty` is honored on map fields, dropping a field whose value is empty
  from the encoded map. Empty follows `encoding/json` semantics — false,
  numeric zero, nil pointer or interface, and zero-length string, array, slice
  or map — and a type may override it by implementing `IsZero() bool`. The
  option is still rejected on positional list fields, where dropping an element
  would shift the ones after it.
- Native Go `map[K]V` fields encode and decode through `plutusType:"Map"` with
  scalar key and value codecs. Entries are sorted by encoded key bytes, so the
  output is deterministic, and duplicate encoded keys are rejected.
- Custom `Marshaler` implementations are honored on slice elements, not just on
  whole fields.

### Changed

- gouroboros 0.192.2 to 0.193.1.

### Removed

- The Maestro backend, `backend/maestro`, and its
  `github.com/maestro-org/go-sdk` dependency. Migrate to `backend/blockfrost`,
  `backend/ogmios` or `backend/utxorpc`; `backend.ChainContext` is unchanged,
  so an out-of-tree context still compiles against it.

### Fixed

- Nested list encoding tags are honored, so an inner list keeps its own
  `DefList`/`IndefList` form instead of inheriting the outer one.
- Map keys held in a slice-backed map round-trip: string and byte key fields
  now decode, where the pair decoder previously mishandled them.
- Duplicate map keys are rejected when encoding, both for struct fields and for
  slice elements, rather than emitting a map the ledger would read with one key
  shadowing another.
- A `Constr` is rejected where a bare Plutus `List` is required — slice fields
  and multi-field map values — instead of silently discarding the constructor
  tag.
- `Bool` requires a constructor tag of 0 or 1 carrying no fields; out-of-range
  tags and constructors with fields are rejected.

## [2.0.1] - 2026-08-19

### Changed

- The Go floor is 1.25.13, raised from 1.25.7 to pick up toolchain
  vulnerability fixes.
- Dependencies: gouroboros 0.190.0 to 0.192.2, bursa 0.16.0 to
  0.16.1-0.20260817190501-1183ee5d009f, plutigo 0.2.0 to 0.3.0, and protobuf
  1.36.11 to 1.36.12. `github.com/btcsuite/btcd/btcutil` is now a direct
  requirement.
- A datum whose stored CBOR is not canonical is rejected in fewer cases. The
  gouroboros bump preserves a datum's original bytes when marshaling, where it
  previously re-encoded through plutigo; the mismatch is still reported when
  the active encoder cannot reproduce the stored bytes. `SetCbor(nil)` and
  `PayToContractAsHash` remain the ways out.

### Fixed

- `plutusencoder` struct tags are validated rather than silently ignored. An
  unknown `plutusType` on the anonymous `_` container field or on a regular
  field, an unknown option, an empty or duplicate option, and a malformed
  `plutusConstr` are all errors now, so a typo can no longer change the encoded
  schema without saying so.

## [2.0.0] - 2026-08-07

Apollo v2 replaces the hand-written `serialization/*` tree with the Blink Labs
ledger packages — [gouroboros](https://github.com/blinklabs-io/gouroboros) for
types, CBOR, scripts, addresses and transactions,
[bursa](https://github.com/blinklabs-io/bursa) for HD wallet derivation and
signing, and [plutigo](https://github.com/blinklabs-io/plutigo) for Plutus
data. The module path is now `github.com/Salvionied/apollo/v2` and the import
path must be updated even where the call sites do not change.

The [v1 to v2 migration guide](docs/v2_migration/MIGRATION.md) carries the
method-by-method mapping; this file records what changed and why. Building
against Apollo v2 requires Go 1.25.7 or newer.

Everything in this release is breaking with respect to 1.8.x — the import path
changes, so individual entries below are not marked. Because the path changes,
the compiler walks you through every renamed type, moved package, changed
signature and removed method: fix the build errors and you have covered the
whole `Changed` and `Removed` lists.

What the compiler cannot tell you is where v2 still compiles and behaves
differently. Read these eight before upgrading:

- **Coin selection changed.** MACS is the default selector, so a given wallet
  will generally choose different inputs and pay a different fee than under v1
  — comparable on plain ADA payments, substantially lower when the payment
  carries native assets. `SetCoinSelector(&LargestFirstSelector{})` restores
  the v1 greedy behavior.
- **Fees are higher for transactions carrying reference scripts.** The Conway
  tiered reference-script fee is now part of the minimum fee. A reference
  script whose per-byte price is absent from the protocol parameters is now an
  error instead of an underpriced transaction.
- **`GetBurns()` returns different numbers.** It now reports the absolute
  quantities burned; previously it was byte-identical to `GetMints()` and
  handed back the signed mint value. `GetMints()` still returns that value.
- **Some addresses your code paid in v1 are now rejected.** An address whose
  payload carries trailing extra-data bytes, or whose bech32 is not the
  canonical encoding of what it decodes to, fails instead of being paid.
- **Mixed-network transactions now fail at `Complete()`** instead of building
  and signing. A context network id outside `{0, 1}` is also rejected.
- **A datum whose stored CBOR does not survive its own re-encoding is now
  rejected**, rather than producing a hash no other tool can match. Accept the
  canonical form with `SetCbor(nil)`, or reference a foreign hash without the
  datum through `PayToContractAsHash`.
- **A single wallet UTxO may now serve as both a spending input and
  collateral**, so a one-UTxO wallet builds script transactions that v1
  refused.
- **The UTxO RPC backend now speaks `utxorpc.v1beta`**, falling back to v1alpha
  on `UNIMPLEMENTED`. Constructing the context is unchanged.

### Added

- Multi-Asset Coin Selection (MACS) as a pluggable `CoinSelector`, and it is
  now the default. `SetCoinSelector(&LargestFirstSelector{})` restores the v1
  greedy behavior. Measured on fees rather than input counts, over transactions
  built through `Complete()` with mainnet parameters: on a 150-transaction
  wallet lifetime of plain ADA payments MACS costs within 0.56% of
  largest-first (25.42 against 25.28 ADA) while ending with one dust UTxO
  rather than ninety, and on a multi-asset payment it is roughly three times
  cheaper (200,437 lovelace over 20 inputs against 623,629 over 286). See
  `docs/design/2026-06-11-macs-coin-selection-design.md`.
- Backend capability reporting: `backend.CapabilityReporter`,
  `backend.CapabilitiesOf`, `backend.Supports` and
  `backend.CapabilityEvaluateTxAdditionalUtxos`. Callers must consult the
  capability before relying on evaluator-supplied UTxOs.
- `ChainContext.EvaluateTx` takes resolved additional UTxOs, so inputs a
  backend cannot yet see on chain (transaction chaining) can be evaluated.
  Blockfrost, Ogmios and Maestro forward them; UTxO RPC declines the
  capability.
- The Conway tiered reference-script fee is included in the minimum fee, wired
  from every backend's per-byte price. A reference script with no per-byte
  price in the protocol parameters is an error rather than an underpriced
  transaction.
- A single wallet UTxO may now serve as both a spending input and collateral,
  matching the ledger and other builders, so a one-UTxO wallet can build a
  script transaction.
- `ogmios.NewOgmiosChainContextFromClients` with the Apollo-owned
  `ogmios.OgmiosClient` and `ogmios.KupoClient` interfaces, for custom
  transports and tests.
- `DatumHash` and `DatumWireCbor` for hashing a datum over the bytes that
  reach the wire.
- Wallet passphrase support: `NewBursaWalletWithPassphrase` and
  `SetWalletFromMnemonicWithPassphrase`.
- `Value` with checked arithmetic: `Add`/`Sub` return an error on uint64
  overflow instead of wrapping.
- A package comment on every package plus a root `doc.go` whose quickstart is
  verified to compile out of tree.

### Changed

- Ledger types come from gouroboros. `conway.ConwayTransactionBody`,
  `conway.ConwayTransaction`, `babbage.BabbageTransactionOutput`,
  `common.MultiAsset[T]`, `common.Datum`, `common.NativeScript` and
  `common.RedeemerKey`/`common.RedeemerValue` replace their v1 counterparts.
- Backend packages moved from `txBuilding/Backend/*ChainContext` to
  `backend/blockfrost`, `backend/maestro`, `backend/ogmios`, `backend/utxorpc`,
  `backend/fixed` and `backend/cache`, and the `ChainContext` interface lives in
  `backend`.
- Version-specific builder methods collapsed into unified ones: `AttachScript`,
  `Mint`, `NewScriptRef`, `AddReferenceInput`, `PayToAddressWithReferenceScript`
  and `PayToContractWithReferenceScript` auto-detect the script type.
  `PayToContract` lost its `isInline` flag, and all staking and delegation
  methods now return `(*Apollo, error)`.
- `NewOgmiosChainContext` takes an Apollo-owned `Config` and
  returns an error, rather than taking `*ogmigo.Client` and `*kugo.Client`. No
  Apollo constructor names a third-party type any more, so the client library
  and its major version stay an implementation detail instead of being frozen
  for the life of 2.x:

  ```go
  // before
  ctx := ogmios.NewOgmiosChainContext(
      ogmigo.New(ogmigo.WithEndpoint("ws://localhost:1337")),
      kugo.New(kugo.WithEndpoint("http://localhost:1442")),
      1,
  )

  // after
  ctx, err := ogmios.NewOgmiosChainContext(ogmios.Config{
      OgmiosEndpoint: "ws://localhost:1337",
      KupoEndpoint:   "http://localhost:1442",
      NetworkId:      1,
  })
  if err != nil {
      return err
  }
  ```

- `PaymentI.ToTxOut()` returns `common.TransactionOutput` instead of
  `*babbage.BabbageTransactionOutput`, and both `ToTxOut()` and `ToValue()` now
  return an error instead of swallowing one. `PaymentI` is implemented by third
  parties, so an era-specific signature could only have been changed in a 3.0.
  Apollo builds Conway bodies, which use the Babbage output format, and reports
  a clear error for any other output type.
- `GetBurns()` returns the absolute quantities of the assets being burned. It
  was previously byte-identical to `GetMints()`, so callers asking for burns
  were handed the signed mint value; `GetMints()` still returns that value,
  negative quantities included.
- `Unit.Quantity` and `Payment.Lovelace` are `int64`, previously `int`, for
  identical precision on 32-bit and 64-bit platforms.
- Addresses are validated before use. A payee whose payload carries trailing
  extra-data bytes, or whose bech32 is not the canonical encoding of what it
  decodes to, is now rejected instead of being accepted and paid. All-uppercase
  bech32 remains valid and is still accepted. Byron addresses are accepted only
  without a bech32 address prefix.
- A transaction mixing networks now fails at `Complete()`.
  `validateAddressNetworks` compares the wallet, change, input and payment
  addresses against the context network id and names the offending address and
  both ids; previously such a transaction built and signed. A context network id
  outside `{0, 1}` is also rejected.
- A datum whose stored CBOR does not survive its own re-encoding is rejected,
  naming both the stored-bytes hash and the wire-bytes hash, rather than
  silently producing a hash no other tool can match. Accept the canonical form
  with `SetCbor(nil)`, or reference a foreign hash without the datum through
  `PayToContractAsHash`.
- The UTxO RPC backend now speaks `utxorpc.v1beta`. Because the connect protocol
  derives the request path from the protobuf package, v1alpha and v1beta are
  independent services, so the first call falls back to v1alpha when the server
  reports v1beta `UNIMPLEMENTED` and remembers the working version for the
  lifetime of the chain context. Nothing else triggers a fallback. Constructing
  the context is unchanged.
- plutigo v0.2.0 removes go-ethereum from the dependency graph, which was
  compiled into every binary built against Apollo for one hash function and
  carried an LGPL-3.0 obligation into this MIT-licensed library. Plutus data
  encoding is byte-identical, so datum hashes are unaffected.

### Removed

- `constants.Network` and `constants.MAINNET`, `constants.TESTNET`,
  `constants.PREVIEW`, `constants.PREPROD`. The enum numbered mainnet `0`, the
  inverse of the Cardano network ids every backend constructor takes — mainnet
  is `1` and testnets are `0` — so `uint8(constants.MAINNET)` selected a
  testnet. Pass the network id directly.
- `constants.BlockfrostBaseUrlTestnet`. That network was retired in 2023; use
  `constants.BlockfrostBaseUrlPreview` or `constants.BlockfrostBaseUrlPreprod`.
- `backend.AddressAmount`, an accidental export with no references anywhere in
  the module.
- The `backend` provider-response parsing helpers `BoundedInt`,
  `BoundedIntFromUint64`, `ParseAssetUnit`, `ParseRedeemerTag`, `ParseFraction`,
  `ParseRational` and `ScriptRefFromBytes` moved to `internal/backendutil` and
  are no longer public API. They were only ever called by the in-tree backends,
  and they now validate their input instead of returning a zero value.
  `backend.ComputeMaxTxFee` and `backend.ValidateAdditionalUtxo` stay exported
  for out-of-tree backends.
- The v1 `serialization/*` package tree, replaced entirely by gouroboros types.
- Builder methods with no direct replacement: `CompleteExact` (use `SetFee` then
  `Complete`), `SetWalletAsChangeAddress` (the wallet is the default change
  address), `SetWalletFromKeypair`, `SetWalletFromBech32`,
  `SetEstimateRequired`, `ConsumeAssetsFromUtxo` (use `ConsumeUTxO`),
  `GetPaymentsLength`, `GetSortedInputs`, and `GetRedeemers`/`UpdateRedeemers`,
  which leaked a private type.

### Fixed

- Metadata never reached the chain. `buildMetadata` returned a `*common.MetaMap`
  without storing its encoding, and gouroboros serializes auxiliary data from
  the stored CBOR, so every transaction with metadata was emitted with
  `auxiliary_data = f6` (CBOR null) while the body committed to an
  `auxiliary_data_hash` over the real map. The transaction could not validate
  and the fee was short by the whole of the metadata's `size * minFeeA`. All
  three entry points were affected.
- Ordinary ADA payments failed across a ~1.15 ADA band of wallet balances, with
  no scripts involved. Dust absorption never converged, because the loop
  compared a dust-inclusive fee against a size-based estimate that cannot know
  about the surcharge, and the coin-selection reserve was the protocol maximum
  fee (876277 lovelace on mainnet) rather than the fee for the transaction being
  built. Sending 2 ADA required a 3.15 ADA balance and now requires 2.17 ADA, so
  wallet sweeps are possible and the top ~0.7 ADA of every wallet is no longer
  unspendable. The fee is now monotone and never settles below a value already
  required by a shape under consideration.
- Claiming a staking reward built a transaction with an empty input set.
  Withdrawals, mints and deposit refunds are implicit inputs, and when they
  covered the selection target on their own, selection returned nothing and the
  body went out with `inputs = []`, which the ledger rejects with
  `InputSetEmptyUTxO`. Selection now contributes exactly one input — preferring
  a pure-ADA UTxO, in canonical order — when no value is required and the caller
  pinned none.
- The script data hash was computed over a preimage that omitted the tag-258 set
  prefix the witness set actually writes for `plutus_data`, so every transaction
  carrying witness (non-inline) datums plus a script was rejected with
  `ScriptIntegrityHashMismatch`. The preimage is now derived from the same
  values the witness set marshals. Separately, empty witness datums are omitted
  from the preimage entirely, which the ledger requires and which broke
  mint-only transactions.
- Datum hashes were computed over re-encoded CBOR rather than the bytes on the
  wire. plutigo normalizes on re-encode, so a datum sourced from chain in a
  non-canonical form was paid to a script address under a hash the dApp's
  off-chain code would never recognize, locking the funds.
- The Ogmios backend decoded every lovelace-valued protocol parameter as zero
  against Ogmios v6.1.0 and later, which encode them as `{"ada": {"lovelace":
  N}}` rather than `{"lovelace": N}`. That zeroed `minFeeConstant`,
  `stakeCredentialDeposit`, `stakePoolDeposit` and `minStakePoolCost`, leaving
  every fee 155381 lovelace short (`FeeTooSmallUTxO`) and mis-balancing
  certificate transactions. Both encodings are now accepted and an unrecognized
  shape or missing required key is an error. Shelley genesis decoding is fixed
  the same way for `activeSlotsCoefficient` (a ratio string), `slotLength`,
  `startTime` (which left `SystemStart` at zero) and `maxReferenceScriptsSize`
  under either spelling.
- The UTxO RPC backend could not build any Plutus transaction. Apollo forwarded
  every resolved spending input as `EvaluateTx`'s `additionalUtxos` without
  consulting `CapabilityEvaluateTxAdditionalUtxos`, and that backend rejects a
  non-empty set outright — which for a script transaction is always. Apollo now
  checks the capability and passes nil otherwise, letting the evaluator resolve
  inputs from its own chain view.
- A bech32 checksum failure silently fell through to base58 in every bech32
  entry point. Every character of a mainnet `addr1...` address is also legal
  base58, so a single mistyped character re-decoded into unrelated bytes and
  Apollo built, balanced and signed a payment to a different recipient without
  an error: 6635 of 7091 single-character corruptions were accepted. The
  human-readable part was ignored, and network nibbles 2-15 and address type
  nibbles 9-13 — neither of which exists on Cardano — were accepted too.
  `resolveCredential`, behind the string forms of `RegisterStake`,
  `DelegateStake` and `DelegateVote`, bypassed the first round of this fix and
  accepted 2697 of 2883 corruptions; it now shares `ParseAddress` with
  everything else.
- Fee estimation counted one witness plus the explicitly registered required
  signers, undercounting by ~102 bytes per missing signature whenever inputs
  span more than one payment credential or a withdrawal needs its stake-key
  signature — measured at 170121 against a 174433 minimum. The count is now
  derived as a set from the wallet, registered signers, distinct payment
  credentials across spending and collateral inputs, and the stake credentials
  behind withdrawals and certificates. It never drops below the old estimate.
- `max_val_size` was parsed by every backend and enforced nowhere, so a wallet
  holding many native assets could build a change output the node refuses with
  `OutputTooBigUTxO` while the transaction stayed inside `max_tx_size`.
  `Complete()` now checks each output's serialized value and names the offending
  output.
- Blockfrost: `UtxoByRef` left `TxHash` empty for `/txs/{hash}/utxos` responses,
  so confirmation polling never completed; `/utils/txs/evaluate` is preferred
  over `/evaluate/utxos`, with a backoff retry for indexing lag, because the
  hosted proxy faults on inline-datum and reference-script inputs;
  `cost_models_raw` is preferred over the named cost models so language views
  match the chain after a cost-model bump; UTxO script hydration is
  parallelized; `OutputIndex` widened to `int64` so its range guard is live on
  32-bit platforms; and the backend reports
  `CapabilityEvaluateTxAdditionalUtxos`, which it does honour.
- Maestro: evaluation reports are validated, and object-shaped
  `additional_utxos` are supported through a direct request, since the SDK's own
  `[]string` type cannot represent them.
- UTxO RPC: Cardano `EvalTx` errors are surfaced instead of being dropped,
  redeemer purpose encoding is validated against the transaction's redeemers,
  and pagination is hardened.
- Execution-unit estimation sends real required-signer witnesses and evaluates a
  balanced, converged draft, so evaluators no longer reject the draft body or
  price the wrong shape. A watch-only `ExternalWallet` is skipped in favor of a
  registered evaluation witness provider.
- Reference-script fee parameters are preserved exactly rather than being
  round-tripped through a lossy representation.
- Collateral handling: `total_collateral` is emitted for an explicit
  `SetCollateralAmount` even alongside `AddCollateral`, an amount below the
  ledger minimum or above the collateral inputs is rejected, an explicit amount
  leaving a sub-min-ADA return is rejected rather than silently forfeiting the
  dust, script-address collateral stays forbidden including when pinned by the
  caller, and collateral is sized inside the fee-convergence loop.
- Protocol-parameter parsing, governance redeemer tags, execution budget checks,
  and completed-transaction size checks are hardened; nil payments, zero-value
  builder state, and invalid pool-registration margins are handled rather than
  panicking or being accepted.
- The default Plutus container encoding is corrected and the documentation
  examples compile.
- The `linux/386` build and the whole test suite pass on 32-bit, and CI now runs
  `go vet` and `go test` there rather than `go build`, which skips `_test.go`
  files and had let a non-compiling 32-bit test tree through.

## Earlier releases

Apollo v1 releases up to and including `v1.8.2` predate this file; see the
[release history](https://github.com/Salvionied/apollo/releases) for those.
