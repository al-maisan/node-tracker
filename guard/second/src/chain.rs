//! The proven execution chain: which block hash is final at a given height.
use crate::block::{Header, HeaderJ};
use crate::codec::{fixed, keccak, pad32, quantity, rlp_item, rlp_list, rlp_str, to_hex, Item};
use crate::http::{Fail, Sources};
use crate::light::Light;
use crate::net::Net;
use crate::{trie, Res, H256};
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashSet};
use std::sync::{Mutex, MutexGuard};

/// EIP-2935 history contract: slot n % 8191 holds the hash of block n.
const HISTORY: &str = "0x0000F90827F1C53a10cb7A02335B175320002935";
const WINDOW: u64 = 8191;
/// Up to this distance walking parent hashes is as cheap as a storage proof.
const SHORT_WALK: u64 = 12;
/// Longest walk by parent hashes, about a week of blocks.
const LONG_WALK: u64 = 50_000;
/// Seconds between looks for newer finality.
const REFRESH: u64 = 30;
/// A finality statement older than this many epochs does not say what is final now.
const FRESH: u64 = 8;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct ProofJ {
    account_proof: Vec<String>,
    balance: String,
    nonce: String,
    code_hash: String,
    storage_hash: String,
    storage_proof: Vec<StorageJ>,
}

#[derive(Deserialize)]
struct StorageJ {
    value: String,
    proof: Vec<String>,
}

fn nodes(list: &[String]) -> Res<Vec<Vec<u8>>> {
    if list.len() > 70 {
        return Err("proof too long".into());
    }
    list.iter().map(|n| crate::codec::data(n)).collect()
}

/// Reads the hash of block `n` from a history-contract proof against `state_root`.
fn history(p: &ProofJ, state_root: &H256, n: u64) -> Res<H256> {
    let mut acc = Vec::new();
    rlp_str(&mut acc, &quantity(&p.nonce)?);
    rlp_str(&mut acc, &quantity(&p.balance)?);
    let storage_root: H256 = fixed(&p.storage_hash)?;
    rlp_str(&mut acc, &storage_root);
    rlp_str(&mut acc, &fixed::<32>(&p.code_hash)?);
    let address = fixed::<20>(HISTORY)?;
    if trie::prove(state_root, &keccak(&address), &nodes(&p.account_proof)?)? != rlp_list(&acc) {
        return Err("history account does not match its proof".into());
    }
    let [slot] = p.storage_proof.as_slice() else { return Err("expected one storage proof".into()) };
    let key = keccak(&pad32(&(n % WINDOW).to_be_bytes())?);
    let proof = nodes(&slot.proof)?;
    let (Item::Str(v), _, []) = rlp_item(trie::prove(&storage_root, &key, &proof)?)? else {
        return Err("bad storage value".into());
    };
    let hash = pad32(v)?;
    if hash != pad32(&quantity(&slot.value)?)? {
        return Err("storage value does not match its proof".into());
    }
    Ok(hash)
}

/// What is known about a height.
#[derive(Debug, PartialEq)]
pub enum Height {
    Final(H256),
    /// Above the newest finalized block, whose number and time are given.
    Above(u64, u64),
}

struct State {
    light: Light,
    /// Heights of the finalized blocks loaded so far, by beacon slot.
    loaded: BTreeMap<u64, u64>,
    known: BTreeMap<u64, Header>,
    top: u64,
    refreshed: u64,
    /// Anchors for which no source has a history proof.
    no_proof: HashSet<u64>,
}

pub struct Chain<'a> {
    net: &'a Net,
    exec: &'a Sources,
    beacon: &'a Sources,
    clock: &'a (dyn Fn() -> u64 + Sync),
    state: Mutex<State>,
}

impl<'a> Chain<'a> {
    pub fn new(
        net: &'a Net,
        exec: &'a Sources,
        beacon: &'a Sources,
        checkpoint: &H256,
        clock: &'a (dyn Fn() -> u64 + Sync),
    ) -> Res<Chain<'a>> {
        Self::over(Light::sync(net, beacon, checkpoint, &|| net.slot_at(clock()))?, net, exec, beacon, clock)
    }

    /// Starts from an already synced light client.
    pub(crate) fn over(
        light: Light,
        net: &'a Net,
        exec: &'a Sources,
        beacon: &'a Sources,
        clock: &'a (dyn Fn() -> u64 + Sync),
    ) -> Res<Chain<'a>> {
        let mut state = State {
            light,
            loaded: BTreeMap::new(),
            known: BTreeMap::new(),
            top: 0,
            refreshed: clock(),
            no_proof: HashSet::new(),
        };
        load_top(exec, &mut state)?;
        Ok(Chain { net, exec, beacon, clock, state: Mutex::new(state) })
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Note for people: newest finalized block, and any trouble following the chain.
    pub fn status(&self) -> (u64, Option<String>) {
        let s = self.lock();
        (s.top, s.light.trouble.clone())
    }

    fn refresh(&self, s: &mut State) -> Res<()> {
        let now = (self.clock)();
        if now < s.refreshed.saturating_add(REFRESH) {
            return Ok(());
        }
        s.refreshed = now;
        s.light.advance(self.net, self.beacon, &|| self.net.slot_at((self.clock)()));
        load_top(self.exec, s)
    }

    /// Says which hash is final at height `n`, or that `n` is not final yet.
    pub fn at(&self, n: u64) -> Res<Height> {
        let mut guard = self.lock();
        let s = &mut *guard;
        if n > s.top {
            self.refresh(s)?;
        }
        if n > s.top {
            let slot = self.net.slot_at((self.clock)());
            if s.light.signed_at == 0 || slot - s.light.signed_at.min(slot) > FRESH * self.net.slots_per_epoch {
                let why = s.light.trouble.as_deref().unwrap_or("sources only have old data");
                return Err(format!("no recent finality statement: {why}"));
            }
            let time = s.known.get(&s.top).map_or(0, |h| h.time);
            return Ok(Height::Above(s.top, time));
        }
        if let Some(h) = s.known.get(&n) {
            return Ok(Height::Final(h.hash));
        }
        load_above(self.exec, s, n)?;
        if let Some(h) = s.known.get(&n) {
            return Ok(Height::Final(h.hash));
        }
        if let Some(h) = self.by_history(s, n)? {
            return Ok(Height::Final(h));
        }
        self.walk(s, n).map(Height::Final)
    }

    /// Steps down with history proofs, each from a proven block to one at most 8191 lower, until `n`.
    /// `None` if no source has the state for a step; what was proven on the way is kept.
    fn by_history(&self, s: &mut State, n: u64) -> Res<Option<H256>> {
        let mut refreshed = false;
        loop {
            let near = s.known.range(n..).next().map(|(k, _)| *k).ok_or("no proven block above")?;
            if near == n {
                return Ok(s.known.get(&n).map(|h| h.hash));
            }
            if near - n <= SHORT_WALK {
                return Ok(None);
            }
            // The newest block first: ordinary nodes have only recent state.
            let from = [s.top, near].into_iter().find(|a| !s.no_proof.contains(a) && (*a == near || a - n <= WINDOW));
            let Some(from) = from else {
                // Nodes drop old state quickly: a newer finalized block may still be provable.
                let top = s.top;
                if !refreshed && top - n <= WINDOW {
                    refreshed = true;
                    self.refresh(s)?;
                    if s.top > top {
                        continue;
                    }
                }
                return Ok(None);
            };
            let target = n.max(from.saturating_sub(WINDOW));
            match self.history_step(s, from, target) {
                Ok(h) => drop(s.known.insert(target, h)),
                Err(_) => drop(s.no_proof.insert(from)),
            }
        }
    }

    fn history_step(&self, s: &State, from: u64, target: u64) -> Res<Header> {
        let anchor = s.known.get(&from).ok_or("unknown anchor")?;
        let key = to_hex(&pad32(&(target % WINDOW).to_be_bytes())?);
        let params = json!([HISTORY, [key], format!("{from:#x}")]);
        self.exec.first(|i| {
            let p: ProofJ = self.exec.call(i, "eth_getProof", params.clone())?.ok_or("no proof")?;
            let hash = history(&p, &anchor.state_root, target)?;
            let h = header_by_hash(self.exec, i, &hash)?;
            match h.number == target {
                true => Ok(h),
                false => Err(Fail::from("history slot holds another height")),
            }
        })
    }

    /// Follows parent hashes down from the nearest proven block above `n`.
    fn walk(&self, s: &mut State, n: u64) -> Res<H256> {
        let mut at = s.known.range(n..).next().map(|(_, h)| h.clone()).ok_or("no proven block above")?;
        if at.number - n > LONG_WALK {
            return Err(format!("block {n} is too far below proven block {}; use an older checkpoint", at.number));
        }
        while at.number > n {
            let low = n.max(at.number.saturating_sub(100));
            let params: Vec<Value> = (low..at.number).rev().map(|k| json!([format!("{k:#x}")])).collect();
            let run = self
                .exec
                .first(|i| {
                    let list = headers(self.exec, i, &params)?;
                    let mut run = Vec::with_capacity(list.len());
                    let (mut want, mut number) = (at.parent, at.number);
                    for j in &list {
                        let h = j.as_ref().ok_or("missing header")?.verify()?;
                        number -= 1;
                        if h.hash != want || h.number != number {
                            return Err("header does not link to the proven chain".into());
                        }
                        want = h.parent;
                        run.push(h);
                    }
                    Ok(run)
                })
                .map_err(|e| format!("cannot link block {n} to block {}: {e}", at.number))?;
            at = run.last().cloned().ok_or("empty walk")?;
            s.known.extend(run.into_iter().map(|h| (h.number, h)));
        }
        Ok(at.hash)
    }
}

/// Fetches headers by number, falling back to blocks where bare headers are not offered.
fn headers(exec: &Sources, i: usize, params: &[Value]) -> Result<Vec<Option<HeaderJ>>, Fail> {
    if exec.bare_headers(i) {
        match exec.batch(i, "eth_getHeaderByNumber", params) {
            Err(e) if e.kind == crate::http::Kind::Bad => exec.no_bare_headers(i),
            r => return r,
        }
    }
    let params: Vec<Value> = params.iter().map(|p| json!([p[0], false])).collect();
    exec.batch(i, "eth_getBlockByNumber", &params)
}

fn header_by_hash(exec: &Sources, i: usize, hash: &H256) -> Result<Header, Fail> {
    let j: HeaderJ = exec.call(i, "eth_getBlockByHash", json!([to_hex(hash), false]))?.ok_or("block not found")?;
    let h = j.verify()?;
    match h.hash == *hash {
        true => Ok(h),
        false => Err("source returned another block".into()),
    }
}

/// Fetches the execution header the light client proved at `slot`; returns its height.
fn load(exec: &Sources, s: &mut State, slot: u64, hash: &H256) -> Res<u64> {
    if let Some(n) = s.loaded.get(&slot) {
        return Ok(*n);
    }
    let h = exec
        .first(|i| header_by_hash(exec, i, hash))
        .map_err(|e| format!("cannot fetch proven block {}: {e}", to_hex(hash)))?;
    let n = h.number;
    s.known.insert(n, h);
    s.loaded.insert(slot, n);
    Ok(n)
}

fn load_top(exec: &Sources, s: &mut State) -> Res<()> {
    let (slot, hash) = s.light.finalized.last_key_value().map(|(k, v)| (*k, *v)).ok_or("nothing is finalized")?;
    s.top = load(exec, s, slot, &hash)?;
    Ok(())
}

/// Loads the lowest finalized block at or above height `n`. Heights grow with slots, so halving finds it.
fn load_above(exec: &Sources, s: &mut State, n: u64) -> Res<()> {
    let all: Vec<(u64, H256)> = s.light.finalized.iter().map(|(k, v)| (*k, *v)).collect();
    let (mut low, mut high) = (0, all.len());
    while low < high {
        let mid = (low + high) / 2;
        match load(exec, s, all[mid].0, &all[mid].1)? >= n {
            true => high = mid,
            false => low = mid + 1,
        }
    }
    Ok(())
}
