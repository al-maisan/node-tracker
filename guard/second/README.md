# second

A second verifier of Ethereum payment claims, written from the specs alone so its answers can be compared with
the Go program. It trusts one beacon checkpoint root and no node.

    second check -exec URL[,URL] -beacon URL[,URL] -checkpoint 0xROOT [-network net.json] -claims FILE.jsonl

Build: `cargo build --release -j4`. Test: `cargo test --release -j4` (offline, a made-up chain with its own validators).

One JSON line per claim, in input order: `{"id","verdict","reason","payment_id"}`. `payment_id` is empty unless PROVEN.

| Verdict | When |
| --- | --- |
| PROVEN | The payment is in a block under proven finality and every claimed field matches. |
| NOT_YET | The transaction is in a self-consistent block above the newest proven finality. The claim's fields are not judged. |
| FALSE | Verified, final evidence contradicts the claim. |
| CANNOT_TELL | Anything else: malformed claim, other chain, zero amount, missing or invalid evidence, possible internal ETH. |

An ETH claim that does not match its transaction is FALSE only if the transaction failed, or if it was a plain transfer
that ran no code (no calldata, exactly 21000 gas, before Glamsterdam). Otherwise ETH may have moved inside a contract
call, so the answer is CANNOT_TELL.

## Limits

- Linking a block more than 8191 below the newest finalized block needs a node that keeps old state (EIP-2935 proofs).
  Without one, the program walks parent hashes, up to about 16000 headers for one block. Free endpoints limit that walk
  to minutes.
- Without old state, blocks more than 50000 below the checkpoint are CANNOT_TELL; use an older checkpoint.
- The local clock decides which slots are in the future.

## Crates

All licences are compatible with GPL-3.

| Crate | Used for | Licence |
| --- | --- | --- |
| blst | BLS signatures | Apache-2.0 |
| k256 | sender recovery | Apache-2.0 OR MIT |
| sha2, sha3 | SHA-256, Keccak-256 | MIT OR Apache-2.0 |
| serde, serde_json | JSON | MIT OR Apache-2.0 |
| ureq | HTTP client | MIT OR Apache-2.0 |

SSZ, RLP and trie code is in this crate. Indirect crates (75 in all with the above) are under MIT, Apache-2.0, ISC,
BSD-3-Clause, Zlib, 0BSD, CC0-1.0, Unlicense, Unicode-3.0 or, for the root certificates in webpki-roots,
CDLA-Permissive-2.0. List them with `cargo tree -e normal,build -f '{p} {l}'`.
