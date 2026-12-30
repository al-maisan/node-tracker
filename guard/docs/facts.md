# Facts behind the payout guard

Checked 2026-12-29. Marks: **[full]** = page or relevant spec/code section opened and read. **[part]** = page opened, only the relevant parts read.
**[search]** = only a search summary. **[chain]** = read from public Ethereum, Base or Unichain RPC nodes (single provider, not proof-checked).
**[mine]** = our own conclusion or arithmetic, not a source's.

## 0. Read this first: Ethereum's signatures are in doubt

- The Ethereum Foundation (EF) says the BN254 curve "should now be treated as insecure", also against normal computers. It asks bridges and rollups that use BN254 proofs to re-check their defences. It says Ethereum L1 is not at risk. **[full]** https://blog.ethereum.org/en/2026/12/06/bn254-security-warning
- Vitalik Buterin: BLS12-381 (validator signatures) is "maybe within nation-state reach, in any case no longer comfortably safe". He bases this on rumours; no attack is published and others doubt it. **[full]** https://theblock.co/news/defi/2026-12-06-vitalik-buterin-says-cryptography-behind-ethereums-validators-is-no-longer-comfortably-safe-450816
- The EF is in "war mode" to replace this cryptography. **[full]** https://blog.ethereum.org/en/2026/12/08/pqai-2
- EIP-8560 (Last Call): from mainnet epoch 501248 (**2027-01-07 06:27:35 UTC**) until the Izar upgrade, blocks with attester slashings are invalid. Its text says finality attacks then carry "no automatic penalty", and that the weak-subjectivity period rests on that cost too. It also says it does not cover "sync committee signatures", where one aggregate key stands for many validators. **[full]** https://eips.ethereum.org/EIPS/eip-8560 (read from the EIPs repo)
- **[mine]** Someone who recovers the one private key behind the summed key of 342+ committee members could sign any header for that committee. The guard cannot detect this from the signature.
- Izar (no date) removes BLS validator signatures **and the sync committee**. Every sync-committee light client, including this guard, stops working then. **[full]** `consensus-specs/specs/izar/beacon-chain.md` introduction and line 595; https://eips.ethereum.org/EIPS/eip-8390 (Draft)

## 1. KelpDAO rsETH theft, 18 April 2026

Sources:
- LayerZero statement, 19 Apr **[full]** https://layerzero.network/blog/kelpdao-incident-statement
- LayerZero report, 18 May **[full]** https://layerzero.network/publications/kelpdao-incident-report.pdf
- rekt.news, 24 Apr **[part, most of it]** https://rekt.news/kelpdao-rekt
- The Block, Kelp's answer **[full]** https://www.theblock.co/post/398204/kelp-dao-shifts-blame-layerzero
- The Block, LayerZero's apology **[full]** https://theblock.co/post/400629/layerzero-issues-public-apology-for-kelp-dao-exploit-response-admits-fault-in-single-verifier-setup
- SecurityWeek: **could not open (HTTP 403)**, [search] only. https://www.securityweek.com/290-million-kelp-dao-crypto-heist-blamed-on-north-korea/

### What happened (UTC)
| When | What | Source |
|---|---|---|
| 6 Mar | A LayerZero Labs developer is tricked into cloning a bad GitHub repo; malware steals session keys | report |
| 30 Mar - 16 Apr | Attacker explores LayerZero's GitHub and Google Cloud | report |
| 16 - 18 Apr | Two internal op-geth nodes, in two clusters and regions, are poisoned | report |
| 18 Apr 16:30 | Flooding (DoS) of the external RPC providers starts; failover leaves only the poisoned nodes | report |
| 18 Apr 17:35:35 | 116,500 rsETH released on Ethereum, block 24908285 | [chain] |

- **The message claimed to come from Unichain, not Ethereum.** The release event shows source id 30320, nonce 308. Unichain's LayerZero endpoint reports id 30320. **[chain]** tx `0x1ae232da212c45f35c1525f851e4c41d529bf18af862d9ce9fd40bf709db4222`
- Source app on Unichain `0xc3eacf0612346366db554c991d7858716db09f58`; adapter on Ethereum `0x85d456b2dff1fd8245387c0bfb64dfb700e98ef3`; rsETH `0xa1290d69c65a6fe4df752f95823fae25cb99e5a7`. **[chain]**
- **Who was lied to:** only LayerZero Labs' DVN (the verifier that signs messages). LayerZero's own monitoring and all other callers got true answers. (statement, report)
- **What checked it:** 1 required DVN, 0 optional. (rekt shows the config.) That DVN signed with its real keys; keys were not stolen (report). Inside the DVN, 2 of 3 signers signed (rekt only).
- **Proof it was fake (rekt):** Unichain's outbound nonce was 307, its rsETH supply was 49.26, and there was no burn or `PacketSent` event. We did not re-check the historic values; both nonces are now 320 **[chain]**.
- **Amounts:** 116,500 rsETH, about $290M (statement) or $292M (report). Two more deliveries of nonce 309 (40,000 rsETH) reverted (rekt). Arbitrum's Security Council froze about 30,766 ETH (rekt).
- **Attribution:** North Korea, high confidence; the TraderTraitor group, medium confidence (CrowdStrike and Mandiant, in the report).

### Where the sources differ
- April statement: node binaries were "swapped". May report: code was injected into the running process memory. The report is newer and more detailed.
- April statement: flooding 10:20-11:40 PT (17:20-18:40 UTC). Report: started 16:30 UTC.

### The blame dispute (we take no side)
- LayerZero: Kelp chose 1-of-1 against advice; the report says an earlier 2-of-2 setup was changed to 1-of-1 by the app owner.
- Kelp: 1-of-1 was LayerZero's documented default, and was "affirmatively confirmed as appropriate"; the breached systems were LayerZero's.
- LayerZero later: "we made a mistake by allowing our DVN to act as a 1/1 DVN for high-value transactions".

### What a proof check would and would not have stopped **[mine]**
- **Would stop:** a signer that must have a valid source-chain proof. Poisoned nodes cannot make a valid proof of an event that did not happen, unless they also break the signatures or the L2's own proof system. Flooding only causes NOT YET or CANNOT TELL.
- **An Ethereum-only guard could not call this claim FALSE.** The source was Unichain, so the right answer is CANNOT TELL, which means do not pay. FALSE needs a proof of Unichain state (nonce 307 at a proven block); see section 6.
- **Would not stop:** the malware, the cloud breach, a payer that ignores the guard, or an attacker who controls the guard's host, code or checkpoint.
- **Simulated:** `TestRsETHTheft` in `internal/l2` replays the lie (not the break-in) with a real Unichain block whose receipt is changed to report the burn. Poisoned nodes alone get CANNOT TELL; with one honest node the answer is FALSE.
- **Trap:** the release on Ethereum is a real, final, successful transfer. A guard asked "did this address receive 116,500 rsETH on Ethereum?" must say PROVEN. PROVEN means "this event is in a finalized block". It does not mean the tokens are backed or not stolen. Aave accepted these tokens as collateral.

## 2. THORChain double refund, 31 October 2026

- The requested page **could not be opened (HTTP 403)**; [search] only: https://cryptobriefing.com/thorchain-pauses-ethereum-reorg-double-refund/
- 11:34 UTC: a one-block Ethereum reorg removed a 10 ETH deposit already credited. The swap missed its price limit, so the vault refunded 10 ETH it never got. A solvency checker paused ETH swaps; nodes stopped ETH outbound in about two minutes. The extra 10 ETH was returned. **[full]** https://coinranking.com/news/thorchain-pauses-swaps-10-chains-reorg-triggers-refund-bug and https://incrypted.com/en/thorchain-protocol-suspended-operations-across-ten-networks-due-to-an-ethereum-outage/
- Sources disagree. Number of chains paused: 10 (the two above) or 12 of 13 (https://magica.com/news/thorchain-pauses-swaps-after-ethereum-reorg-double-refund **[full]**). Cause: the two above say the deposit never landed; magica says one deposit was seen twice. No THORChain primary report was found.
- **[mine]** Paying only on a finalized header stops this. A valid receipt proof against a non-final header does not. The guard should also key each payout to one deposit (transaction hash and log), so one deposit is never paid twice.

## 3. Existing proof checkers

| Tool | Licence | Receipt checked | Tx inclusion checked | Finality and age |
|---|---|---|---|---|
| Helios | MIT | yes, all receipts of the block | yes, all transactions | serves non-final blocks too |
| Colibri | MIT; `src/server` has a PolyForm Noncommercial file | yes, Merkle proof | yes, same index | `latest` needs no finality |
| Nimbus verified proxy | MIT or Apache-2.0 per file | yes, all receipts | not checked by us | not checked by us |
| SP1 Helios | MIT (Cargo.toml) | no; can commit the receipts root | no | finalized updates only |
| Bridge Sentinel | commercial | no public technical proof | says it checks the burn or lock | not stated |

**Helios** (`ref/helios`, commit 088f19e) **[full, cited code]**
- Receipt: rebuilds the receipts root from every receipt, `core/src/execution/proof.rs:136-147`; then ties each receipt to its transaction by position, `:149-190`.
- Block: header hash and transactions root are recomputed, `ethereum/src/spec.rs:68-93`. Transaction hashes and senders are rechecked in `validate_block` just below.
- One receipt: `core/src/execution/providers/rpc.rs:392`. It looks up the block by hash and does not say if it is finalized. **[mine]**
- Logs: `rpc.rs:118` and `:435`. Returned logs are proven real, but missing logs are not detected (an empty answer fetches no receipts).
- Signatures: 2/3 needed, `ethereum/consensus-core/src/consensus_core.rs:176`. The latest head uses a lower bar, `safety_threshold`, `:512`.
- Old checkpoint: warning only, unless `strict_checkpoint_age` is set, `ethereum/src/consensus.rs:517-526`. Limit is 14 days, `ethereum/src/config/networks.rs:125`.
- **Mainnet Gloas is not scheduled in this copy** (`networks.rs:119-120`, `u64::MAX`), so it will fail after 26 January unless updated.
- OP Stack mode trusts the sequencer's signature (`opstack/src/consensus.rs`), not a proof of L2 state.
- Missing for us: a FALSE answer, a finalized-only mode, stale-head handling, and matching to a claim (who, what, how much).

**Colibri** **[full, verifier code]** https://github.com/corpus-core/colibri-stateless
- `src/chains/eth/verifier/verify_receipt_proof.c` checks the transaction proof and the receipt proof at the same index. It can also prove that no log was left out (`verify_logs_completeness.c`, max 4,096 blocks).
- Its threat model warns that `latest` can be reorged and advises `finalized`. It has a second check of the committee against a checkpoint provider. Its "2 to 4 months" weak-subjectivity figure is out of date (section 4). https://corpus-core.gitbook.io/specification-colibri-stateless/specifications/ethereum/threat-model **[full]**

**SP1 Helios** **[full, README]** https://github.com/succinctlabs/sp1-helios : a zero-knowledge light client for contracts. Supports Gloas since v1.3.0. Same sync-committee trust. Its PLONK proofs are, to our knowledge, checked on BN254, so the EF warning applies (**[mine]**, not verified in its code).

**Bridge Sentinel (Blockaid)** **[full]** https://www.blockaid.io/bridge-sentinel , https://crypto.news/blockaid-bridge-sentinel-cross-chain-security/ : an extra LayerZero DVN with screening, limits and pause. We found no statement that it checks consensus proofs.

**Others, repo description only:** Snowbridge (Apache-2.0), Hyperbridge (Apache-2.0), DendrETH (GPL-3.0), ChainSafe Spectre (GPL-3.0, last push 2024).

**[mine]** We found none that gives PROVEN / NOT YET / FALSE / CANNOT TELL for a deposit.

## 4. How far the sync committee can be trusted

- 512 members, new every 256 epochs (about 27.3 hours). Light clients need 2/3, so 342. **[full]** `consensus-specs/presets/mainnet/altair.yaml:15-17`, `specs/altair/light-client/sync-protocol.md:573`. The spec's minimum of 1 participant is **not** a safe limit.
- Not slashable. The fix, EIP-7657, is Stagnant. It advises adding other safeguards above 16,384 ETH (512 x 32). **[part]** https://eips.ethereum.org/EIPS/eip-7657
- EIP-8390 gives 901,505 validators holding 42,328,615 ETH, and calls the committee 0.06% of the validator set. **[full]** https://eips.ethereum.org/EIPS/eip-8390
- Chance that an attacker holds 342+ seats in one committee: 8.3e-54 with 1/3 of the stake, 1.2e-14 with 1/2. **[part]** https://forum.polkadot.network/t/snowforks-analysis-of-sync-committee-security/2712 ; we recomputed the same numbers. With 60%: 8.9e-4 per period **[mine]**.
- Cost estimates: Colibri says about $67B (22.4M ETH at $3,000) to own enough validators. That is the cost of **buying** a committee, not of bribing or hacking current members, or of breaking BLS. 342 seats at 32 ETH is 10,944 ETH, none of it at risk of slashing **[mine]**.
- **Checkpoint age (weak subjectivity).** Spec tables **[full]**: 3,532 epochs today for large stake (`specs/electra/weak-subjectivity.md`), 1,566 epochs at 33.5M ETH from Gloas (`specs/gloas/weak-subjectivity.md`). At 42.3M ETH: about 15.7 days today, **about 7.1 days after Gloas [mine]**. Helios' 14 days is then too long. The spec's reasoning also assumes slashing, which stops on 7 January.

### Full-stake finality proofs
- "The Signal" design (Boundless): proves Casper finality over all attestations. Needs 85% participation, looks ahead 10 epochs at most, cost about $30 per epoch in July 2025. It states that its proofs alone do not give economic finality. **[full]** https://ethresear.ch/t/the-signal-ethereum-casper-ffg-finality-proofs/22841
- **No usable endpoint found.** `signal.boundless.network` now redirects to an unrelated blog post, and the GitHub repos `boundless-xyz/Signal-Ethereum` and `The-Signal` return 404. Licence unknown. Checked 2026-12-29.
- EIP-8390 says "implementations exist today" but names none.
- **[mine]** Checking attestations directly (full stake, no zero-knowledge proof) is possible but heavy. It still relies on BLS and on the checkpoint.

## 5. Glamsterdam

**Date: epoch 505600, slot 16179200, 26 January 2027 14:40:23 UTC (timestamp 1800974423).**
- Set in `consensus-specs/configs/mainnet.yaml:60`, in https://github.com/eth-clients/mainnet (`config.yaml`, `genesis.json`), and in geth v1.17.12, which cites the decision of ACD call 251: https://github.com/ethereum/go-ethereum/releases/tag/v1.17.12 **[full]**
- Not yet updated: ethereum.org says "Date not yet confirmed", and the EIP-7773 mainnet row is empty. We found no EF blog post for mainnet. **[part]** https://ethereum.org/roadmap/glamsterdam/ , https://eips.ethereum.org/EIPS/eip-7773
- Sepolia and Hoodi already serve Gloas light-client data, so we can test now. **[chain]**

**EIP-7708, ETH transfer logs** **[full]** https://eips.ethereum.org/EIPS/eip-7708 ; geth `core/evm.go:147`, `core/types/log.go:70`
- Address `0xfffffffffffffffffffffffffffffffffffffffe`
- topic 0 `0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef` (same as ERC-20 Transfer); topic 1 = from; topic 2 = to; data = amount in wei, 32 bytes.
- **Yes, top-level transactions log too**, before all other logs. Also CALL, CREATE, CREATE2 and SELFDESTRUCT. No log for zero value, transfers to self, reverted calls, fees, or beacon withdrawals.
- **[mine]** After the fork, ETH paid through a contract wallet can be proven from the receipt. Before the fork only top-level ETH transfers can, using the transaction plus receipt status; internal ones are CANNOT TELL. The log address must be checked, or a fake token could pose as ETH.

**EIP-7732, finalized execution hash** **[full]** `consensus-specs/specs/gloas/light-client/{sync-protocol,full-node}.md`
- The light-client header no longer holds an execution header, only `execution_block_hash` and its proof (index 2856).
- That hash is the bid's **`parent_block_hash`**, not the finalized block's own payload. **[mine]** A deposit in the finalized beacon block's own payload is NOT YET until a later finalized header covers it.
- The guard must fetch the execution header itself and check that its keccak equals this hash.
- New proof indexes: finalized root 735, current committee 2945, next committee 2946 (before: 169, 86, 87).
- Fork version `0x07000000`.

**Execution header.** Two new fields at the end; order from geth `core/types/block.go` and execution-specs `amsterdam/blocks.py` **[full]**:
1-15 parentHash, sha3Uncles, miner, stateRoot, transactionsRoot, receiptsRoot, logsBloom, difficulty, number, gasLimit, gasUsed, timestamp, extraData, mixHash, nonce; 16 baseFeePerGas; 17 withdrawalsRoot; 18 blobGasUsed; 19 excessBlobGas; 20 parentBeaconBlockRoot; 21 requestsHash; **22 blockAccessListHash (EIP-7928); 23 slotNumber (EIP-7843)**.

**Receipts and transactions:** no format change: status, cumulativeGasUsed, logsBloom, logs; types 0 to 4. The last receipt's cumulative gas may no longer equal the header's gasUsed, because refunds count differently (EIP-7778 **[full]**, https://eips.ethereum.org/EIPS/eip-7778 ). Do not use that as a check.

**After that:** Hegota schedules EIP-8141, a new transaction type whose receipt is `[cumulative_gas_used, payer, [[status, gas_used, logs], ...]]` with **no overall status**. The EF favours Q1 2027. An unknown receipt type must give CANNOT TELL. **[part]** https://eips.ethereum.org/EIPS/eip-8141 , https://eips.ethereum.org/EIPS/eip-8081

## 6. Layer 2: what on L1 proves an L2 receipt

Shared path: finalized L1 header -> L1 state root -> contract storage proof -> L2 root -> L2 block hash -> parent hashes back to the deposit's block -> receiptsRoot -> receipt.
All addresses, slots and values below are **[chain]**, read at L1 block ~26735764. Contracts can be upgraded, so pin and re-check them.

### OP Mainnet and Unichain (same dispute games)
- OP portal `0xbEb5Fc579115071764c7423A4f12eDde41f106Ed` (v7.5.1); Unichain portal `0x0bd48f6B86a26D3a217d0Fa6FfE2B491B956A7a2`.
- DisputeGameFactory `0xEAB7DE19B50083C1a7b95e01fF19Ace614C83536`; AnchorStateRegistry `0xC004D3d0EAd9d2F9CdF4f59704c869ACa139b52E`.
- **Game type 9: the root is a "super root" covering several chains.** super root = keccak(0x01, timestamp as 8 bytes, then chainId and output root for each chain). We confirmed this on a live game listing chains 10 and 130 (Unichain). Code written for one output root per game will not work.
- output root = keccak(version, stateRoot, messagePasserStorageRoot, latestBlockhash), each 32 bytes. **[full]** `Hashing.sol`, `Encoding.sol` in https://github.com/ethereum-optimism/optimism
- Slots: factory `_disputeGames` = mapping at **103**, key keccak(abi.encode(type, root, extraData)), value = type (4 bytes), created time (8), game address (20); verified on both factories. `_disputeGameList` = 104. Registry: anchorGame 2, blacklist mapping 5, respected type and retirement time 6, finality delay 7 (verified on OP; layout file for `develop`).
- Game slot 0: createdAt (bytes 0-7 from the right), resolvedAt (8-15), status (16); status 2 = defender wins.
- Time: 3.5-day clock (longer if disputed) + 3.5-day finality delay, so about 7 days or more.
- Games made before 14 Dec 2026 are retired. Lagoon activates on 11 Jan 2027 and adds transaction type 0x7D and an `opGasRefund` receipt field. **[part]** https://docs.chainstack.com/docs/op-stack-lagoon-upgrade

### Base (no longer the standard OP proof system)
- Portal `0x49048044D57e1C92A77f79988d21Fa8fAF74E97e`; factory `0x43edB88C4B80fDD2AdFF2412A7BebF9dF42cB40e`; registry `0x909f6cf47ed12f010A796527f562bFc26C7F4E72`.
- **Game type 621, AggregateVerifier.** Root = one output root. We recomputed a live root from L2 block 76758360 and it matched. Also, status is in game slot 0 as above.
- **One proof is enough** (threshold 1): secure hardware (TEE) or zero-knowledge (ZK). 5 days with one, 1 day with both; registry delay 0. **[part]** https://docs.base.org/specifications/base-protocol/proofs/proof-contracts , https://docs.base.org/upgrades/azul/proofs
- L2BEAT: upgrades have no delay; one Base multisig manages the TEE allowlist. **[part]** https://l2beat.com/scaling/projects/base
- **[mine]** The ZK path uses the SP1 verifier, so ask whether the BN254 warning applies before trusting it.

### Arbitrum One
- Rollup `0x4DCeB440657f21083db8aDd07665f8ddBe1DCfc0`; Outbox `0x0B9857ae2D4A3DBe74ffE1d7DF045bb7F96E4840`.
- Rollup slot **116** = latest confirmed assertion hash; slot **117** = mapping of assertions. First word, from the right: firstChildBlock (8 bytes), secondChildBlock (8), createdAtBlock (8), isFirstChild (1), status (1; 2 = confirmed). Outbox slot **3** = mapping sendRoot -> **L2 block hash**. Verified live.
- Simplest proof: Outbox `roots[sendRoot]` gives a confirmed L2 block hash directly. Or: assertion hash = keccak(parent hash, keccak(state), inbox hash), where the state holds the L2 block hash and send root. **[full]** `RollupLib.sol`, `GlobalState.sol`, `RollupCore.sol`, `AbsOutbox.sol` in https://github.com/OffchainLabs/nitro-contracts
- Confirm period 45,818 L1 blocks (about 6.4 days); disputes can take about two periods, plus a 2-day grace period (14,400 blocks). **[part]** https://docs.arbitrum.io/bold/bold-gentle-introduction

### What each level of evidence can say **[mine]**
| Evidence | Proves | Does not prove | Highest answer |
|---|---|---|---|
| Sequencer answer or signature | the sequencer said so | anything on L1; it can change | CANNOT TELL |
| L2 batch data in a finalized L1 block | the input order is fixed | the result, unless we run the L2 ourselves | NOT YET |
| Proposed game or pending assertion | someone posted a bond, or one proof, for this root | that the root is right; it can still lose | NOT YET |
| Confirmed assertion / resolved, final, respected game that is not blacklisted, retired or paused | the L1 contracts accepted this L2 block | that the contracts, their upgrade keys, or the TEE/ZK system are honest | PROVEN, under stated L2 trust |

L2 PROVEN therefore takes days, not minutes, and is a weaker claim than L1 PROVEN. It should be labelled so.

## 7. Not verified
- SecurityWeek and CryptoBriefing pages (403). CoinDesk and The Defiant pages on Kelp also refused us.
- Historic Unichain nonce and supply on 18 April (needs an archive node).
- Whether SP1 verifiers used by Base and SP1 Helios depend on BN254.
- Storage slots for "paused" and "respected when created" on the OP and Base contracts.
- Whether today's ACDE call 252 changes the Glamsterdam date.
