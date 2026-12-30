//! Tests against a small made-up chain with its own validators, served by honest and lying sources.
use crate::block::{receipt, ReceiptJ, TxJ};
use crate::chain::{Chain, Height};
use crate::claim::{Answer, Claim, Verdict};
use crate::codec::{data, keccak, pad32, rlp_list, rlp_str, to_hex};
use crate::engine::{Engine, Printer};
use crate::http::{Fail, Kind, Sources, Transport};
use crate::light::Light;
use crate::net::Net;
use crate::ssz::{chunks, merkleize, pair, u64_leaf};
use crate::{trie, H256};
use blst::min_pk::{AggregateSignature, SecretKey};
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

const TOKEN: &str = "0x00000000000000000000000000000000000000aa";
const ALICE: &str = "0x00000000000000000000000000000000000a11ce";
const BOB: &str = "0x0000000000000000000000000000000000000b0b";
const CONTRACT: &str = "0x00000000000000000000000000000000000000cc";
const SPE: u64 = 4;
const PERIOD: u64 = 8 * SPE;
/// First Gloas slot in the second half of the simulated chain.
const GLOAS_SLOT: u64 = 3 * PERIOD;

fn net() -> Net {
    let forks: Vec<Value> = ["altair", "bellatrix", "capella", "deneb", "electra", "fulu"]
        .iter()
        .enumerate()
        .map(|(i, n)| json!({"name": n, "epoch": 0, "version": format!("0x0{}000000", i + 1)}))
        .chain([json!({"name": "gloas", "epoch": GLOAS_SLOT / SPE, "version": "0x07000000"})])
        .collect();
    let j = json!({"name": "sim", "chain_id": 1, "genesis_time": 1000, "genesis_validators_root": h32(7),
        "seconds_per_slot": 10, "slots_per_epoch": SPE, "epochs_per_sync_committee_period": 8, "forks": forks});
    Net::parse(&j.to_string()).unwrap()
}

fn h32(n: u64) -> String {
    to_hex(&pad32(&n.to_be_bytes()).unwrap())
}

fn word(a: &str) -> String {
    format!("0x{}{}", "0".repeat(24), &a[2..])
}

struct Keys {
    secret: Vec<SecretKey>,
    json: Value,
    root: H256,
}

/// Two alternating committees.
fn keys(period: u64) -> &'static Keys {
    static K: OnceLock<Vec<Keys>> = OnceLock::new();
    &K.get_or_init(|| {
        (0..2u8)
            .map(|p| {
                let secret: Vec<SecretKey> = (0..512u16)
                    .map(|i| {
                        let mut ikm = [p; 32];
                        ikm[..2].copy_from_slice(&i.to_be_bytes());
                        SecretKey::key_gen(&ikm, &[]).unwrap()
                    })
                    .collect();
                let raw: Vec<[u8; 48]> = secret.iter().map(|s| s.sk_to_pk().to_bytes()).collect();
                let leaf = |k: &[u8; 48]| merkleize(chunks(k), 1);
                let root = pair(&merkleize(raw.iter().map(leaf).collect(), 9), &leaf(&raw[0]));
                let hex: Vec<String> = raw.iter().map(|k| to_hex(k)).collect();
                Keys { secret, json: json!({"pubkeys": hex, "aggregate_pubkey": hex[0]}), root }
            })
            .collect()
    })[(period % 2) as usize]
}

/// Hash of the tree node `g`, given some fixed nodes; the rest is filler.
fn sparse(set: &BTreeMap<u64, H256>, g: u64) -> H256 {
    if let Some(h) = set.get(&g) {
        return *h;
    }
    match set.keys().any(|k| k.ilog2() > g.ilog2() && k >> (k.ilog2() - g.ilog2()) == g) {
        true => pair(&sparse(set, 2 * g), &sparse(set, 2 * g + 1)),
        false => keccak(&g.to_be_bytes()),
    }
}

fn proof(set: &BTreeMap<u64, H256>, mut g: u64) -> Vec<String> {
    let mut out = Vec::new();
    while g > 1 {
        out.push(to_hex(&sparse(set, g ^ 1)));
        g /= 2;
    }
    out
}

fn trie_proof(items: &[(Vec<u8>, &[u8])], key: &H256) -> (H256, Vec<String>) {
    let path = trie::nibbles(key);
    let (mut items, mut depth, mut out) = (items, 0, Vec::new());
    loop {
        out.push(to_hex(&trie::node(items, depth)));
        if items.len() == 1 {
            return (keccak(&data(&out[0]).unwrap()), out);
        }
        let shared = |d: usize| items.iter().all(|i| i.0[d] == items[0].0[d]);
        if shared(depth) {
            while shared(depth) {
                depth += 1;
            }
            continue;
        }
        let from = items.iter().position(|i| i.0[depth] == path[depth]).unwrap();
        let n = items[from..].iter().take_while(|i| i.0[depth] == path[depth]).count();
        items = &items[from..from + n];
        depth += 1;
    }
}

/// The simulated world. Slot s holds beacon block s with execution block s.
struct World {
    blocks: Vec<Value>,
    receipts: Vec<Value>,
    history: BTreeMap<u64, Value>,
    headers: Vec<Value>,
    roots: Vec<H256>,
    states: Vec<BTreeMap<u64, H256>>,
}

fn txs(n: u64) -> (Vec<Value>, Vec<Value>) {
    let tx = |nonce: u64, to: &str, value: u64, input: &str| {
        json!({"type": "0x2", "chainId": "0x1", "nonce": format!("{nonce:#x}"), "maxPriorityFeePerGas": "0x1",
            "maxFeePerGas": format!("{:#x}", n + 1), "gas": "0x5208", "to": to, "value": format!("{value:#x}"), "input": input,
            "accessList": [], "yParity": "0x1", "r": h32(5), "s": h32(9)})
    };
    let log = |addr: &str, topics: Vec<String>, data: String| json!({"address": addr, "topics": topics, "data": data});
    let sig = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef".to_string();
    let transfer = |amount: u64| log(TOKEN, vec![sig.clone(), word(ALICE), word(BOB)], h32(amount));
    let dirty = format!("0x01{}", &word(BOB)[4..]);
    let bloom = format!("0x{}", "00".repeat(256));
    let mut gas = 0;
    let mut receipt = |used: u64, status: u8, logs: Vec<Value>| {
        gas += used;
        json!({"type": "0x2", "status": format!("0x{status}"), "cumulativeGasUsed": format!("{gas:#x}"), "logsBloom": bloom, "logs": logs})
    };
    (
        vec![
            tx(0, BOB, 1000 + n, "0x"),
            tx(1, CONTRACT, 77, "0x01"),
            tx(2, CONTRACT, 0, "0x02"),
            tx(3, BOB, 5000, "0x"),
        ],
        vec![
            receipt(21000, 1, vec![]),
            receipt(60000, 1, vec![transfer(500), log(TOKEN, vec![sig.clone(), word(ALICE), word(BOB), h32(3)], "0x".into())]),
            receipt(
                90000,
                1,
                vec![
                    transfer(600),
                    log(TOKEN, vec![sig.clone(), word(ALICE), dirty], h32(601)),
                    log(TOKEN, vec![sig.clone(), word(ALICE), word(BOB)], format!("{}00", h32(602))),
                    log("0xfffffffffffffffffffffffffffffffffffffffe", vec![sig.clone(), word(ALICE), word(BOB)], h32(603)),
                    log(TOKEN, vec![h32(1), word(ALICE), word(BOB)], h32(604)),
                ],
            ),
            receipt(21000, 0, vec![]),
        ],
    )
}

const TOP: u64 = 5 * PERIOD;

fn world() -> &'static World {
    static W: OnceLock<World> = OnceLock::new();
    W.get_or_init(|| {
        let n = net();
        let mut w = World {
            blocks: vec![],
            receipts: vec![],
            history: BTreeMap::new(),
            headers: vec![],
            roots: vec![],
            states: vec![],
        };
        let mut hashes: Vec<H256> = Vec::new();
        for s in 0..=TOP {
            // Execution block.
            let parent = hashes.last().copied().unwrap_or([9; 32]);
            let slots: Vec<(H256, Vec<u8>)> = (s.saturating_sub(60)..s)
                .map(|k| {
                    let mut v = Vec::new();
                    rlp_str(&mut v, &hashes[k as usize]);
                    (keccak(&pad32(&k.to_be_bytes()).unwrap()), v)
                })
                .collect();
            let mut items: Vec<(Vec<u8>, &[u8])> = slots.iter().map(|(k, v)| (trie::nibbles(k), v.as_slice())).collect();
            items.sort();
            let storage_root = if items.is_empty() { [1; 32] } else { keccak(&trie::node(&items, 0)) };
            let mut acc = Vec::new();
            for part in [&[1][..], &[], &storage_root, &[3; 32]] {
                rlp_str(&mut acc, part);
            }
            let acc = rlp_list(&acc);
            let (me, other) = (keccak(&data("0x0000F90827F1C53a10cb7A02335B175320002935").unwrap()), [0x5a; 32]);
            let mut accounts = vec![(trie::nibbles(&me), acc.as_slice()), (trie::nibbles(&other), &[0xc1, 0x80][..])];
            accounts.sort();
            let (state_root, account_proof) = trie_proof(&accounts, &me);
            for (k, (key, v)) in (s.saturating_sub(60)..s).zip(&slots) {
                w.history.insert(
                    s << 32 | k,
                    json!({"accountProof": account_proof, "balance": "0x0", "nonce": "0x1", "codeHash": to_hex(&[3; 32]),
                        "storageHash": to_hex(&storage_root), "storageProof": [
                            {"key": h32(k), "value": to_hex(&v[1..]), "proof": trie_proof(&items, key).1}]}),
                );
            }
            let (tx, rc) = txs(s);
            let mut tx = tx;
            let enc: Vec<Vec<u8>> = tx
                .iter_mut()
                .map(|t| {
                    let (e, v) = serde_json::from_value::<TxJ>(t.clone()).unwrap().encode().unwrap();
                    t["hash"] = json!(to_hex(&v.hash));
                    e
                })
                .collect();
            let renc: Vec<Vec<u8>> =
                rc.iter().map(|r| receipt(&serde_json::from_value::<ReceiptJ>(r.clone()).unwrap(), 2).unwrap().0).collect();
            let mut block = json!({"parentHash": to_hex(&parent), "sha3Uncles": h32(1), "miner": ALICE, "stateRoot": to_hex(&state_root),
                "transactionsRoot": to_hex(&trie::list_root(&enc)), "receiptsRoot": to_hex(&trie::list_root(&renc)),
                "logsBloom": format!("0x{}", "00".repeat(256)), "difficulty": "0x0", "number": format!("{s:#x}"),
                "gasLimit": "0x3938700", "gasUsed": "0x5208", "timestamp": format!("{:#x}", 1000 + s * 10), "extraData": "0x7273",
                "mixHash": h32(2), "nonce": "0x0000000000000000", "baseFeePerGas": "0x7", "withdrawalsRoot": h32(3),
                "blobGasUsed": "0x0", "excessBlobGas": "0x0", "parentBeaconBlockRoot": h32(4), "requestsHash": h32(5)});
            if s >= GLOAS_SLOT {
                block["blockAccessListHash"] = json!(h32(6));
                block["slotNumber"] = json!(format!("{s:#x}"));
            }
            let hash = header_hash(&block);
            block["hash"] = json!(to_hex(&hash));
            block["transactions"] = json!(tx);
            hashes.push(hash);
            w.blocks.push(block);
            w.receipts.push(json!(rc));

            // Beacon block.
            let gloas = s >= GLOAS_SLOT;
            let p = n.period(s);
            let fin = finalized_at(s);
            let fin_root = w.roots.get(fin as usize).copied().unwrap_or_default();
            let g = if gloas { [2945, 2946, 735] } else { [86, 87, 169] };
            let state = BTreeMap::from([(g[0], keys(p).root), (g[1], keys(p + 1).root), (g[2], fin_root)]);
            let state_root = sparse(&state, 1);
            let (mut body, mut exec) = (BTreeMap::new(), json!(null));
            // A Gloas header proves the parent's execution block.
            let block_hash = if gloas { hashes[s as usize - 1] } else { hash };
            if gloas {
                body.insert(2856, block_hash);
            } else {
                exec = json!({"parent_hash": to_hex(&parent), "fee_recipient": ALICE, "state_root": h32(1), "receipts_root": h32(2),
                    "logs_bloom": format!("0x{}", "00".repeat(256)), "prev_randao": h32(3), "block_number": s.to_string(),
                    "gas_limit": "1", "gas_used": "1", "timestamp": "5", "extra_data": "0x7273", "base_fee_per_gas": "256",
                    "block_hash": to_hex(&hash), "transactions_root": h32(4), "withdrawals_root": h32(5),
                    "blob_gas_used": "0", "excess_blob_gas": "0"});
                body.insert(25, payload_root(&exec));
            }
            let body_root = sparse(&body, 1);
            let parent_root = w.roots.last().copied().unwrap_or_default();
            let leaves = vec![u64_leaf(s), u64_leaf(3), parent_root, state_root, body_root];
            w.roots.push(merkleize(leaves, 3));
            let mut header = json!({"beacon": {"slot": s.to_string(), "proposer_index": "3", "parent_root": to_hex(&parent_root),
                "state_root": to_hex(&state_root), "body_root": to_hex(&body_root)},
                "execution_branch": proof(&body, if gloas { 2856 } else { 25 })});
            match gloas {
                true => header["execution_block_hash"] = json!(to_hex(&block_hash)),
                false => header["execution"] = exec,
            }
            w.headers.push(header);
            w.states.push(state);
        }
        w
    })
}

fn finalized_at(slot: u64) -> u64 {
    (slot / SPE).saturating_sub(2) * SPE
}

/// Independent recomputation of the header hash and payload root for the simulated data.
fn header_hash(b: &Value) -> H256 {
    let mut p = Vec::new();
    for k in ["parentHash", "sha3Uncles", "miner", "stateRoot", "transactionsRoot", "receiptsRoot", "logsBloom", "difficulty",
        "number", "gasLimit", "gasUsed", "timestamp", "extraData", "mixHash", "nonce", "baseFeePerGas", "withdrawalsRoot",
        "blobGasUsed", "excessBlobGas", "parentBeaconBlockRoot", "requestsHash", "blockAccessListHash", "slotNumber"] {
        let Some(v) = b[k].as_str() else { continue };
        let qty = ["difficulty", "number", "gasLimit", "gasUsed", "timestamp", "baseFeePerGas", "blobGasUsed", "excessBlobGas", "slotNumber"];
        let raw = if qty.contains(&k) { crate::codec::quantity(v).unwrap() } else { data(v).unwrap() };
        rlp_str(&mut p, &raw);
    }
    keccak(&rlp_list(&p))
}

fn payload_root(e: &Value) -> H256 {
    let f = |k: &str| -> H256 { crate::codec::fixed(e[k].as_str().unwrap()).unwrap() };
    let n = |k: &str| u64_leaf(e[k].as_str().unwrap().parse().unwrap());
    let mut fee = [0; 32];
    fee[..20].copy_from_slice(&data(ALICE).unwrap());
    let mut extra = [0; 32];
    extra[..2].copy_from_slice(b"rs");
    let mut bloom = [0; 32];
    for _ in 0..3 {
        bloom = pair(&bloom, &bloom);
    }
    merkleize(
        vec![f("parent_hash"), fee, f("state_root"), f("receipts_root"), bloom, f("prev_randao"), n("block_number"), n("gas_limit"),
            n("gas_used"), n("timestamp"), pair(&extra, &u64_leaf(2)), n("base_fee_per_gas"), f("block_hash"), f("transactions_root"),
            f("withdrawals_root"), n("blob_gas_used"), n("excess_blob_gas")],
        5,
    )
}

/// An update attested at `slot`, signed at `slot + 1` by `signers` members.
fn update(slot: u64, signers: usize, committee: bool) -> Value {
    let (n, w) = (net(), world());
    let st = &w.states[slot as usize];
    let g = if slot >= GLOAS_SLOT { [2946, 735] } else { [87, 169] };
    let mut version = [0; 32];
    version[..4].copy_from_slice(&n.version(slot));
    let fork = pair(&version, &n.genesis_validators_root);
    let mut domain = [0; 32];
    domain[0] = 7;
    domain[4..].copy_from_slice(&fork[..28]);
    let msg = pair(&w.roots[slot as usize], &domain);
    let k = keys(n.period(slot + 1));
    let dst = b"BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_";
    let sigs: Vec<_> = k.secret[..signers].iter().map(|s| s.sign(&msg, dst, &[])).collect();
    let agg = AggregateSignature::aggregate(&sigs.iter().collect::<Vec<_>>(), false).unwrap().to_signature();
    let mut bits = [0u8; 64];
    (0..signers).for_each(|i| bits[i / 8] |= 1 << (i % 8));
    let mut u = json!({"attested_header": w.headers[slot as usize], "finalized_header": w.headers[finalized_at(slot) as usize],
        "finality_branch": proof(st, g[1]), "signature_slot": (slot + 1).to_string(),
        "sync_aggregate": {"sync_committee_bits": to_hex(&bits), "sync_committee_signature": to_hex(&agg.to_bytes())}});
    if committee {
        u["next_sync_committee"] = keys(n.period(slot) + 1).json.clone();
        u["next_sync_committee_branch"] = json!(proof(st, g[0]));
    }
    u
}

type Tamper = Box<dyn Fn(&str, &mut Value) + Send + Sync>;

/// Serves the world; `http://liar` replies pass through `tamper` first.
struct Server {
    updates: Mutex<BTreeMap<String, Value>>,
    tamper: Tamper,
    signers: usize,
    head: u64,
    history: bool,
}

impl Server {
    fn answer(&self, method: &str, p: &Value) -> Option<Value> {
        let w = world();
        let num = |v: &Value| usize::from_str_radix(v.as_str()?.strip_prefix("0x")?, 16).ok();
        match method {
            "eth_getBlockByNumber" | "eth_getHeaderByNumber" => w.blocks.get(num(&p[0])?).cloned(),
            "eth_getBlockByHash" => w.blocks.iter().find(|b| b["hash"] == p[0]).cloned(),
            "eth_getBlockReceipts" => w.receipts.get(num(&p[0])?).cloned(),
            "eth_getTransactionByHash" => {
                let n = w.blocks.iter().position(|b| b["transactions"].as_array().unwrap().iter().any(|t| t["hash"] == p[0]))?;
                Some(json!({"blockNumber": format!("{n:#x}")}))
            }
            "eth_getProof" if self.history => {
                let (at, key) = (num(&p[2])? as u64, num(&p[1][0])? as u64);
                w.history.get(&(at << 32 | key)).cloned()
            }
            _ => None,
        }
    }

    fn beacon(&self, path: &str) -> Value {
        let mut memo = self.updates.lock().unwrap();
        if let Some(v) = memo.get(path) {
            return v.clone();
        }
        let v = if let Some(root) = path.strip_prefix("/eth/v1/beacon/light_client/bootstrap/") {
            let w = world();
            let s = w.roots.iter().position(|r| to_hex(r) == root).unwrap();
            let g = if s as u64 >= GLOAS_SLOT { 2945 } else { 86 };
            json!({"data": {"header": w.headers[s], "current_sync_committee": keys(net().period(s as u64)).json,
                "current_sync_committee_branch": proof(&w.states[s], g)}})
        } else if path.ends_with("finality_update") {
            json!({"data": update(self.head - 1, self.signers, false)})
        } else {
            let q: Vec<u64> = path.split(['=', '&']).filter_map(|x| x.parse().ok()).collect();
            json!((q[0]..q[0] + q[1]).filter(|p| p * PERIOD + 20 < self.head).map(|p| json!({"data": update(p * PERIOD + 20, self.signers, true)})).collect::<Vec<_>>())
        };
        memo.insert(path.into(), v.clone());
        v
    }
}

impl Transport for Server {
    fn send(&self, url: &str, body: Option<&[u8]>) -> Result<Vec<u8>, Fail> {
        let (host, path) = url[7..].split_at(url[7..].find('/').unwrap_or(url.len() - 7));
        if host == "down" {
            return Err(Fail { kind: Kind::Bad, msg: "timeout".into() });
        }
        let lie = |what: &str, v: &mut Value| {
            if host == "liar" {
                (self.tamper)(what, v)
            }
        };
        let Some(body) = body else {
            let mut v = self.beacon(path);
            lie(path.rsplit('/').next().unwrap(), &mut v);
            return Ok(v.to_string().into_bytes());
        };
        let req: Value = serde_json::from_slice(body).unwrap();
        let one = |r: &Value| {
            let m = r["method"].as_str().unwrap();
            let mut v = self.answer(m, &r["params"]).unwrap_or(Value::Null);
            lie(m, &mut v);
            json!({"jsonrpc": "2.0", "id": r["id"], "result": v})
        };
        Ok(match req.as_array() {
            Some(l) => json!(l.iter().map(one).collect::<Vec<_>>()),
            None => one(&req),
        }
        .to_string()
        .into_bytes())
    }

    fn sleep(&self, _: Duration) {}
}

fn server(head: u64, signers: usize, history: bool, tamper: Tamper) -> Arc<Server> {
    Arc::new(Server { updates: Mutex::new(BTreeMap::new()), tamper, signers, head, history })
}

/// Runs claims with checkpoint slot 8 and the clock at `head`.
fn check(s: Arc<Server>, exec: &str, beacon: &str, claims: &[Value]) -> Vec<Answer> {
    check_from(s, exec, beacon, claims, None)
}

/// As `check`; with `light`, skips syncing.
fn check_from(s: Arc<Server>, exec: &str, beacon: &str, claims: &[Value], light: Option<&Light>) -> Vec<Answer> {
    let n = net();
    let clock_at = 1000 + s.head * 10 + 3;
    let (exec, beacon) = (Sources::new(exec, s.clone()).unwrap(), Sources::new(beacon, s).unwrap());
    let clock = move || clock_at;
    let chain = match light {
        Some(l) => Chain::over(l.clone(), &n, &exec, &beacon, &clock),
        None => Chain::new(&n, &exec, &beacon, &world().roots[8], &clock),
    };
    let chain = match chain {
        Ok(c) => c,
        Err(e) => return vec![Answer::unknown(e); claims.len()],
    };
    let engine = Engine { exec: &exec, chain: &chain, chain_id: 1, workers: 2 };
    let list = claims.iter().map(|c| Claim::parse(c.to_string().as_bytes()).unwrap()).enumerate().collect();
    let out = Mutex::new(vec![None; claims.len()]);
    engine.run(list, &|k, a| out.lock().unwrap()[k] = Some(a));
    out.into_inner().unwrap().into_iter().map(Option::unwrap).collect()
}

fn honest(head: u64) -> Arc<Server> {
    server(head, 512, true, Box::new(|_, _| ()))
}

fn eth(block: u64, i: usize, to: &str, amount: u64) -> Value {
    json!({"id": "x", "chain_id": 1, "asset": "ETH", "tx_hash": world().blocks[block as usize]["transactions"][i]["hash"],
        "to": to, "amount": amount.to_string()})
}

fn token(block: u64, i: usize, index: u64, amount: u64) -> Value {
    let mut c = eth(block, i, BOB, amount);
    c["asset"] = json!(TOKEN);
    c["log_index"] = json!(index);
    c
}

fn verdicts(a: &[Answer]) -> Vec<Verdict> {
    a.iter().map(|a| a.verdict).collect()
}

use Verdict::{CannotTell as C, False as F, NotYet as N, Proven as P};

#[test]
fn answers_before_and_after_gloas() {
    for (head, b) in [(3 * PERIOD - 4, 2 * PERIOD + 1), (TOP, 4 * PERIOD + 3), (TOP, GLOAS_SLOT), (TOP, GLOAS_SLOT - 1), (TOP, 2)] {
        let gloas = b >= GLOAS_SLOT;
        let with = |mut c: Value, k: &str, v: &str| {
            c[k] = json!(v);
            c
        };
        let other_tx = world().blocks[b as usize + 1]["transactions"][1]["hash"].clone();
        let mut elsewhere = token(b, 1, 0, 500);
        elsewhere["tx_hash"] = other_tx;
        elsewhere["log_index"] = json!(3);
        let plain_miss = if gloas { C } else { F };
        let cases = vec![
            (eth(b, 0, BOB, 1000 + b), P),
            (eth(b, 1, CONTRACT, 77), P),
            (token(b, 1, 0, 500), P),
            (token(b, 2, 2, 600), P),
            (with(token(b, 2, 2, 600), "from", ALICE), P),
            (with(token(b, 2, 2, 600), "from", BOB), F),
            (with(token(b, 2, 2, 600), "to", ALICE), F),
            (with(token(b, 2, 2, 600), "asset", CONTRACT), F),
            (token(b, 2, 2, 601), F),
            (token(b, 1, 1, 3), F),    // ERC-721 shape
            (token(b, 2, 3, 601), F),  // dirty address topic
            (token(b, 2, 4, 602), F),  // 33-byte data
            (token(b, 2, 0, 600), F),  // index within the transaction
            (token(b, 2, 0, 500), F),  // another transaction's log
            (token(b, 2, 99, 600), F),
            (token(b, 2, 6, 604), F), // not a Transfer event
            (with(token(b, 2, 5, 603), "asset", "0xfffffffffffffffffffffffffffffffffffffffe"), C),
            (token(b, 2, 5, 603), F),
            (elsewhere, F),
            (eth(b, 0, BOB, 1), plain_miss),
            (eth(b, 0, ALICE, 1000 + b), plain_miss),
            (eth(b, 1, BOB, 77), C), // could be internal ETH
            (eth(b, 1, CONTRACT, 78), C),
            (eth(b, 2, BOB, 600), C), // a token payment claimed as ETH
            (eth(b, 3, BOB, 5000), F), // failed transaction
            (eth(b, 0, BOB, 0), C),
            (with(eth(b, 0, BOB, 1), "tx_hash", &h32(1)), C),
        ];
        let claims: Vec<Value> = cases.iter().map(|c| c.0.clone()).collect();
        for history in [true, false] {
            let got = check(server(head, 512, history, Box::new(|_, _| ())), "http://a", "http://b", &claims);
            for ((c, want), got) in cases.iter().zip(&got) {
                assert_eq!(got.verdict, *want, "block {b}: {c} {got:?}");
                assert_eq!(got.verdict == P, !got.payment_id.is_empty());
            }
            let tx = world().blocks[b as usize]["transactions"][2]["hash"].as_str().unwrap();
            assert_eq!(got[3].payment_id, format!("1:{tx}:log:0"));
        }
    }
}

#[test]
fn not_yet_until_final() {
    let last = finalized_at(TOP - 1);
    // In Gloas the finalized header proves the execution block before it.
    let got = check(honest(TOP), "http://a", "http://b", &[eth(last - 1, 0, BOB, 1000 + last - 1), eth(last, 0, BOB, 1000 + last), eth(TOP, 1, BOB, 1)]);
    assert_eq!(verdicts(&got), [P, N, N]);
}

/// The first source invents a newer block holding an old transaction.
#[test]
fn invented_new_block_does_not_hide_a_payment() {
    let mut fake = world().blocks[TOP as usize].clone();
    fake["transactions"] = world().blocks[70]["transactions"].clone();
    fake["transactionsRoot"] = world().blocks[70]["transactionsRoot"].clone();
    fake["hash"] = json!(to_hex(&header_hash(&fake)));
    let tamper: Tamper = Box::new(move |m, v| match m {
        "eth_getBlockByNumber" => *v = fake.clone(),
        "eth_getTransactionByHash" => *v = json!({"blockNumber": format!("{TOP:#x}")}),
        _ => {}
    });
    let s = shared(tamper);
    let c = [eth(70, 0, BOB, 1070)];
    assert_eq!(verdicts(&check(s.clone(), "http://liar", "http://b", &c)), [N]);
    assert_eq!(verdicts(&check(s, "http://liar,http://a", "http://b", &c)), [P]);
}

#[test]
fn stale_finality_is_not_not_yet() {
    let s = honest(TOP);
    let n = net();
    let (exec, beacon) = (Sources::new("http://a", s.clone()).unwrap(), Sources::new("http://b", s).unwrap());
    let clock = || 1000 + TOP * 10 + 5000;
    // The clock is a few periods on, and no source has updates for them.
    let chain = Chain::new(&n, &exec, &beacon, &world().roots[TOP as usize - 4], &clock);
    assert!(chain.is_err() || chain.unwrap().at(TOP).is_err());
}

#[test]
fn needs_two_thirds() {
    let c = [eth(70, 0, BOB, 1070)];
    let run = |n| check(server(TOP, n, true, Box::new(|_, _| ())), "http://a", "http://b", &c)[0].verdict;
    assert_eq!((run(341), run(342)), (C, P));
}

#[test]
fn falls_back_to_the_honest_source() {
    let c = [eth(70, 0, BOB, 1070), token(130, 2, 2, 600), token(130, 2, 2, 601)];
    let lie: fn() -> Tamper = || Box::new(|_, v| *v = json!({"blockNumber": "0x3"}));
    for first in ["http://down", "http://liar"] {
        let got = check(server(TOP, 512, false, lie()), &format!("{first},http://a"), &format!("{first},http://b"), &c);
        assert_eq!(verdicts(&got), [P, P, F]);
    }
    let got = check(server(TOP, 512, false, lie()), "http://liar", "http://b", &c);
    assert_eq!(verdicts(&got), [C, C, C]);
    assert_eq!(verdicts(&check(honest(TOP), "http://a", "http://down", &c)), [C, C, C]);
}

/// Every JSON leaf, as a path.
fn leaves(v: &Value, at: &mut Vec<String>, out: &mut Vec<Vec<String>>) {
    let kids: Vec<(String, &Value)> = match v {
        Value::Object(m) => m.iter().map(|(k, v)| (k.clone(), v)).collect(),
        Value::Array(a) => a.iter().enumerate().map(|(i, v)| (i.to_string(), v)).collect(),
        _ => vec![],
    };
    if kids.is_empty() {
        out.push(at.clone());
    }
    for (k, v) in kids {
        at.push(k);
        leaves(v, at, out);
        at.pop();
    }
}

fn mutate(v: &mut Value, how: usize) {
    *v = match (how, v.as_str()) {
        (0, Some(s)) if !s.is_empty() => {
            let (head, last) = s.split_at(s.len() - 1);
            json!(format!("{head}{}", if last == "1" { "2" } else { "1" }))
        }
        (1, Some(s)) if s.len() > 3 => {
            let c = if &s[2..3] == "1" { "2" } else { "1" };
            json!(format!("{}{c}{}", &s[..2], &s[3..]))
        }
        (2, _) => Value::Null,
        (3, _) => json!("0x"),
        (4, _) => json!([]),
        _ => json!("é0"),
    }
}

/// The only source lies in one place at a time. A true claim must never turn FALSE, nor a false one PROVEN.
#[test]
fn single_lies_never_flip_an_answer() {
    let b = 130u64;
    let claims = [eth(b, 0, BOB, 1000 + b), token(b, 2, 2, 600), token(b, 2, 2, 601), eth(b, 1, BOB, 77), eth(b, 3, BOB, 5000)];
    let w = world();
    let source = Sources::new("http://b", honest(TOP)).unwrap();
    let light = Light::sync(&net(), &source, &w.roots[8], &|| TOP).unwrap();
    let mut kinds = 0;
    for (method, sample) in [
        ("eth_getBlockByNumber", w.blocks[b as usize].clone()),
        ("eth_getBlockByHash", w.blocks[b as usize].clone()),
        ("eth_getHeaderByNumber", w.blocks[b as usize].clone()),
        ("eth_getBlockReceipts", w.receipts[b as usize].clone()),
        ("eth_getTransactionByHash", json!({"blockNumber": "0x82"})),
    ] {
        let mut paths = Vec::new();
        leaves(&sample, &mut Vec::new(), &mut paths);
        for path in paths {
            for how in 0..6 {
                let p = path.clone();
                let tamper: Tamper = Box::new(move |m, v| {
                    if m == method {
                        let ptr = p.iter().map(|k| format!("/{k}")).collect::<String>();
                        if let Some(v) = v.pointer_mut(&ptr) {
                            mutate(v, how);
                        }
                    }
                });
                let s = shared(tamper);
                let got = verdicts(&check_from(s, "http://liar", "http://b", &claims, Some(&light)));
                let fine = got[..2].iter().all(|v| [P, C, N].contains(v))
                    && [F, C, N].contains(&got[2])
                    && [C, N].contains(&got[3])
                    && [F, C, N].contains(&got[4]);
                assert!(fine, "{method} {path:?} {how}: {got:?}");
                kinds += 1;
            }
        }
    }
    assert!(kinds > 1000, "{kinds}");
}

/// A server at TOP whose honest beacon replies are computed once.
fn shared(tamper: Tamper) -> Arc<Server> {
    with_history(tamper, false)
}

fn with_history(tamper: Tamper, history: bool) -> Arc<Server> {
    static MEMO: OnceLock<BTreeMap<String, Value>> = OnceLock::new();
    let memo = MEMO.get_or_init(|| {
        let s = honest(TOP);
        check(s.clone(), "http://a", "http://b", &[eth(70, 0, BOB, 1070)]);
        let m = s.updates.lock().unwrap().clone();
        m
    });
    let s = server(TOP, 512, history, tamper);
    *s.updates.lock().unwrap() = memo.clone();
    s
}

/// Any change to what the light client relies on must stop it, never move it.
#[test]
fn light_client_rejects_any_lie() {
    let claim = [token(130, 2, 2, 600)];
    let memo = shared(Box::new(|_, _| ())).updates.lock().unwrap().clone();
    let mut cases = Vec::new();
    for (path, sample) in memo {
        let name = path.rsplit('/').next().unwrap().to_string();
        let mut paths = Vec::new();
        leaves(&sample, &mut Vec::new(), &mut paths);
        // One of the 512 identical-looking keys is enough.
        paths.retain(|p| !p.contains(&"pubkeys".to_string()) || p.last().unwrap() == "77");
        cases.extend(paths.into_iter().flat_map(|p| [0, 2].map(|how| (name.clone(), p.clone(), how))));
    }
    assert!(cases.len() > 300, "{}", cases.len());
    std::thread::scope(|scope| {
        for part in cases.chunks(cases.len().div_ceil(4)) {
            let claim = &claim;
            scope.spawn(move || {
                for (name, p, how) in part {
                    let (on, ptr) = (name.clone(), p.iter().map(|k| format!("/{k}")).collect::<String>());
                    let how = *how;
                    let tamper: Tamper = Box::new(move |m, v| {
                        if m == on {
                            mutate(v.pointer_mut(&ptr).unwrap(), how);
                        }
                    });
                    let got = check(shared(tamper), "http://a", "http://liar", claim)[0].verdict;
                    // A lie in the newest finality update leaves earlier finality usable. The proven slot
                    // of a signature may move without effect while the fork and committee stay the same.
                    let harmless = name == "finality_update" || p.iter().any(|k| k == "signature_slot");
                    assert!(got == C || got == P && harmless, "{name} {p:?} {how}: {got:?}");
                }
            });
        }
    });
}

#[test]
fn history_proof_lies_are_rejected() {
    let n = net();
    let clock = || 1000 + TOP * 10 + 3;
    let run = |tamper: Tamper| {
        let s = with_history(tamper, true);
        let exec = Sources::new("http://liar", s.clone()).unwrap();
        let beacon = Sources::new("http://b", s).unwrap();
        let chain = Chain::new(&n, &exec, &beacon, &world().roots[8], &clock).unwrap();
        (100..148).map(|k| chain.at(k).ok()).collect::<Vec<_>>()
    };
    let want: Vec<Option<Height>> = (100..148usize)
        .map(|k| Some(Height::Final(crate::codec::fixed(world().blocks[k]["hash"].as_str().unwrap()).unwrap())))
        .collect();
    assert_eq!(run(Box::new(|_, _| ())), want);
    // Without header lists only storage proofs can link the lower blocks.
    let no_lists = |m: &str, v: &mut Value| {
        if m == "eth_getHeaderByNumber" || m == "eth_getBlockByNumber" {
            *v = Value::Null;
        }
    };
    let proven = run(Box::new(no_lists));
    assert!(proven.iter().zip(&want).all(|(g, w)| g.is_none() || g == w));
    assert!(proven.iter().flatten().count() > 15, "{}", proven.iter().flatten().count());
    let mut paths = Vec::new();
    let sample = world().history[&(147 << 32 | 110)].clone();
    leaves(&sample, &mut Vec::new(), &mut paths);
    for path in paths.into_iter().filter(|p| p.last().unwrap() != "key") {
        let ptr: String = path.iter().map(|k| format!("/{k}")).collect();
        for how in 0..6 {
            let ptr = ptr.clone();
            let got = run(Box::new(move |m, v| {
                no_lists(m, v);
                if m == "eth_getProof" {
                    if let Some(v) = v.pointer_mut(&ptr) {
                        mutate(v, how);
                    }
                }
            }));
            assert!(got.iter().zip(&want).all(|(g, w)| g.is_none() || g == w));
            assert!(got.iter().flatten().count() < proven.iter().flatten().count(), "{path:?} {how}");
        }
    }
    // Links swapped for another real block's header must fail, not mislead.
    let got = run(Box::new(|m, v| {
        if m == "eth_getHeaderByNumber" || m == "eth_getBlockByNumber" {
            *v = world().blocks[120].clone();
        }
    }));
    assert!(got.iter().zip(&want).all(|(g, w)| g.is_none() || g == w) && got.contains(&None));
}

#[test]
fn printer_keeps_order() {
    let out = Mutex::new(Vec::new());
    let print = |l: &str| out.lock().unwrap().push(l.to_string());
    let p = Printer::new(vec!["a".into(), "b".into()], &print);
    p.put(1, Answer::unknown("later"));
    assert!(out.lock().unwrap().is_empty());
    p.put(0, Answer::unknown("quote \" and \n"));
    let got = out.lock().unwrap();
    assert_eq!(got.len(), 2);
    assert!(got[0].starts_with(r#"{"id":"a","#) && !got[0].contains('\n'));
}
