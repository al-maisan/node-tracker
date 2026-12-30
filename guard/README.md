# payout-guard

Answers one question: **was this payment really made**, on Ethereum or on four layer-2 networks?
It trusts no node. It trusts one thing you give it: a recent checkpoint.

> Trial version, not audited. Run it beside your payment process and let it only report.
> It must not release real money before an outside security audit.

| Answer | Meaning | What to do |
|---|---|---|
| `PROVEN` | signatures and proofs show exactly this payment in a finalized block | see "What PROVEN does not mean" |
| `NOT_YET` | the payment is in a block that is not final | wait |
| `FALSE` | proven data contradicts the claim | do not pay |
| `CANNOT_TELL` | evidence is missing, invalid or not supported | do not pay; look at the reason |

It never replaces a missing proof with weaker evidence, such as a vote among nodes.

## Use

```
go build -o payout-guard ./cmd/payout-guard
./payout-guard check -exec URL,.. -beacon URL,.. -checkpoint 0xROOT -claims claims.jsonl
./payout-guard check -exec URL,.. -beacon URL,.. -checkpoint 0xROOT -l2 10=URL,.. -l2 8453=URL,.. -claims claims.jsonl
./payout-guard status -exec URL,.. -beacon URL,.. -checkpoint 0xROOT
./payout-guard watch  -exec URL,.. -beacon URL,.. -checkpoint 0xROOT
```

One claim per line:

```json
{"id":"1","chain_id":1,"asset":"ETH","tx_hash":"0x..","to":"0x..","amount":"1000000000000000000"}
{"id":"2","chain_id":1,"asset":"0xTOKEN","tx_hash":"0x..","log_index":144,"from":"0x..","to":"0x..","amount":"112030000"}
```

- `amount` is in the smallest unit. `from` is optional and must match if given.
- `log_index` counts over the whole block. Tokens need it; ETH claims must not have it.
- **Pay each `payment_id` once.** It is the same for every claim of the same payment. The guard keeps no record of what you paid.
- `watch` prints a new `status` line whenever a chain's answer or the finalized block changes.
- Give several endpoints from unrelated providers. Each piece of evidence is taken from any of them that has it. Payments more than about 20 minutes old need one that serves old `eth_getProof` (an archive node). Without one the guard follows parent hashes instead: up to about 8,000 headers for a day, so allow more time.
- `status` says `pay`, `hold` or `stop` for the chain. `pay` means proofs are available; each payment still needs its own `PROVEN`. There is one line for Ethereum and one for each `-l2` network. It says `hold` if finality was not followed for more than 7 days, for example because the checkpoint was that old at the start.

The checkpoint is the root of a finalized beacon block, under 7 days old. **It is the one thing the guard takes on trust: if an attacker picks it, every answer is worthless.** Let the guard ask services run by different organisations:

```
./payout-guard check -checkpoint-from https://beaconstate.ethstaker.cc,https://mainnet.checkpoint.sigp.io,https://beaconstate-mainnet.chainsafe.io -exec URL,.. -beacon URL,.. -claims claims.jsonl
```

- At least two must name the same checkpoint. If any other one contradicts it, the guard does not start.
- Services that do not answer are logged and do not count.
- The guard cannot see who runs a service, so choose them yourself. There is a [community list](https://github.com/eth-clients/checkpoint-sync-endpoints).
- With your own beacon node, take the root from there and give it with `-checkpoint 0xROOT` instead.

## How a payment is proven

1. The checkpoint fixes a sync committee (512 validator seats). Each committee signs in the next one.
2. At least 342 seats must sign a header that names a finalized block. That gives a finalized execution block hash.
3. The payment's block is linked to that hash by parent hashes, or by a proof from the block-hash history contract (EIP-2935).
4. The block's transactions and receipts are fetched whole. Both tries are rebuilt and must match the header.
5. The claim is compared with that data only. Fields that no hash covers (such as a receipt's transaction hash) are ignored.

## What PROVEN does not mean

- **Not safe if the signature scheme breaks.** Ethereum's validator signatures (BLS12-381) are in doubt since December 2026, and from 7 January 2027 conflicting votes are no longer slashed (EIP-8560). Sync-committee seats were never slashed. The guard cannot notice a forged signature. See `docs/facts.md`.
- It does not say that a token is honest, backed or not stolen: it says that the token contract logged this transfer.
- ETH moved inside a contract call is `CANNOT_TELL`; receipts do not show it before Glamsterdam.
- A token log in the form that NFTs use is `CANNOT_TELL`: some tokens write amounts that way.

## Layer-2 networks

Give `-l2 CHAIN_ID=URL,..` for OP Mainnet (10), Unichain (130), Base (8453) or Arbitrum One (42161). Without it, their claims are `CANNOT_TELL`.

`PROVEN` then means: the network's contracts on Ethereum have accepted the state that holds the payment. **That is weaker than `PROVEN` on Ethereum**, and the answer says so in `trust`:

| Network | Also rests on |
|---|---|
| all four | the network's contracts and whoever may upgrade them |
| OP Mainnet, Unichain | the fault-proof game: somebody honest had to challenge a wrong state in time |
| Base | one proof, from trusted hardware or a ZK system |
| Arbitrum One | the challenge game; the contracts' owner can confirm a state at once |

- Acceptance takes days. Until then the answer is `NOT_YET`. A sequencer's word is never enough.
- `status` says `stop` if a network's contracts were changed or its bridge is paused, and `hold` if Ethereum has accepted no new block of it for longer than normal, or no node can show one.
- After a contract upgrade the answer is `CANNOT_TELL` until the new contracts are checked and pinned in `internal/l2/networks.go`.
- Sources: L1 needs old `eth_getProof`, and `eth_getLogs` for Arbitrum. Without an archive node on the layer-2 side, older payments may be `CANNOT_TELL`.

## Dependencies

node-tracker itself gains none; this is a separate module.

| Module | Why |
|---|---|
| `consensys/gnark-crypto` | BLS12-381 signatures, pure Go |
| `decred/secp256k1` | the signer of a transaction |
| `golang.org/x/crypto` | Keccak-256 |
