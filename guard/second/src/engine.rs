//! Runs claims: finds their blocks, verifies each block once, and judges.
use crate::block::{Block, BlockJ, Body, ReceiptJ};
use crate::chain::{Chain, Height};
use crate::claim::{Answer, Claim, Verdict};
use crate::codec::{quantity_u64, to_hex};
use crate::http::{Fail, Kind, Sources};
use crate::{Res, H256};
use serde::Deserialize;
use serde_json::{json, Value};
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Mutex;
use std::time::Duration;

const LOOKUP: usize = 50;
const BUSY_TRIES: u32 = 4;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct WhereJ {
    block_number: Option<String>,
}

pub struct Engine<'a> {
    pub exec: &'a Sources,
    pub chain: &'a Chain<'a>,
    pub chain_id: u64,
    pub workers: usize,
}

/// A block, and whether it is final.
struct Evidence {
    block: Block,
    index: HashMap<H256, usize>,
    fin: bool,
}

impl Engine<'_> {
    /// Asks source `i` which blocks hold these transactions. The replies are only hints.
    fn hints(&self, i: usize, txs: &[H256]) -> Result<Vec<Option<u64>>, Fail> {
        let params: Vec<Value> = txs.iter().map(|t| json!([to_hex(t)])).collect();
        let list = self.exec.batch::<WhereJ>(i, "eth_getTransactionByHash", &params)?;
        Ok(list.into_iter().map(|w| quantity_u64(&w?.block_number?).ok()).collect())
    }

    /// First hint for each transaction, asking further sources only for those still missing.
    fn locate(&self, txs: &[H256]) -> HashMap<H256, u64> {
        let mut found = HashMap::new();
        for part in txs.chunks(LOOKUP) {
            // What stays missing after all sources is reported by the caller.
            let _ = self.exec.first(|i| {
                let missing: Vec<H256> = part.iter().filter(|t| !found.contains_key(*t)).copied().collect();
                let hints = self.hints(i, &missing)?;
                found.extend(missing.iter().zip(&hints).filter_map(|(t, n)| Some((*t, (*n)?))));
                match hints.contains(&None) {
                    true => Err(Fail::from("transaction not found")),
                    false => Ok(()),
                }
            });
        }
        found
    }

    /// Fetches block `n` and verifies header, position in the chain, and both tries.
    fn evidence(&self, n: u64) -> Res<Evidence> {
        let height = self.chain.at(n)?;
        let number = format!("{n:#x}");
        let body: Body = self
            .exec
            .first(|i| {
                let b: BlockJ = self.exec.call(i, "eth_getBlockByNumber", json!([number, true]))?.ok_or("block not found")?;
                let b = b.verify()?;
                if b.header.number != n {
                    return Err("source returned another height".into());
                }
                match height {
                    Height::Final(h) if h != b.header.hash => Err("block is not on the finalized chain".into()),
                    Height::Above(_, t) if b.header.time <= t => Err("block time is before the finalized block".into()),
                    _ => Ok(b),
                }
            })
            .map_err(|e| format!("no source proves block {n}: {e}"))?;
        let receipts = self
            .exec
            .first(|i| {
                let list: Vec<ReceiptJ> = self.exec.call(i, "eth_getBlockReceipts", json!([number]))?.ok_or("no receipts")?;
                Ok(body.receipts(&list)?)
            })
            .map_err(|e| format!("no source proves the receipts of block {n}: {e}"))?;
        let index = body.txs.iter().enumerate().map(|(i, t)| (t.hash, i)).collect();
        Ok(Evidence { block: Block { body, receipts }, index, fin: matches!(height, Height::Final(_)) })
    }

    /// `None` if the transaction is not in this block.
    fn judge(e: &Evidence, c: &Claim) -> Option<Answer> {
        let i = *e.index.get(&c.tx)?;
        if e.fin {
            return Some(c.judge(&e.block, i));
        }
        let n = e.block.body.header.number;
        Some(Answer::new(Verdict::NotYet, format!("the transaction is in block {n}, which is not final yet")))
    }

    /// Looks for a final answer in blocks other sources name, when block `tried` gave only `answer`.
    fn retry(&self, c: &Claim, tried: u64, mut answer: Answer) -> Answer {
        let mut seen = BTreeSet::from([tried]);
        for i in 0..self.exec.len() {
            let hint = (0..BUSY_TRIES).find_map(|k| match self.hints(i, &[c.tx]) {
                Err(e) if e.kind == Kind::Busy && k + 1 < BUSY_TRIES => {
                    self.exec.pause(Duration::from_secs(2 << k));
                    None
                }
                r => Some(r.ok().and_then(|l| l.first().copied().flatten())),
            });
            let Some(n) = hint.flatten() else { continue };
            if !seen.insert(n) {
                continue;
            }
            match self.evidence(n).map(|e| Self::judge(&e, c)) {
                Ok(Some(a)) if a.verdict != Verdict::NotYet => return a,
                Ok(Some(a)) => answer = a,
                Ok(None) | Err(_) => {}
            }
        }
        answer
    }

    fn group(&self, n: u64, claims: &[(usize, Claim)]) -> Vec<Answer> {
        let e = self.evidence(n);
        let judge = |c: &Claim| {
            let answer = match &e {
                Ok(e) => Self::judge(e, c).unwrap_or_else(|| {
                    Answer::unknown(format!("the transaction is not in block {n}, where a source placed it"))
                }),
                Err(why) => Answer::unknown(why.as_str()),
            };
            // A lying source can invent an unfinished block or a wrong place; ask the others.
            match &e {
                Ok(e) if e.fin && e.index.contains_key(&c.tx) => answer,
                _ => self.retry(c, n, answer),
            }
        };
        claims.iter().map(|(_, c)| judge(c)).collect()
    }

    /// Answers every claim, calling `emit` as answers become known.
    pub fn run(&self, claims: Vec<(usize, Claim)>, emit: &(dyn Fn(usize, Answer) + Sync)) {
        let mut valid = Vec::new();
        for (k, c) in claims {
            match c.precheck(self.chain_id) {
                Ok(()) => valid.push((k, c)),
                Err(e) => emit(k, Answer::unknown(e)),
            }
        }
        let txs: BTreeSet<H256> = valid.iter().map(|(_, c)| c.tx).collect();
        let found = self.locate(&txs.into_iter().collect::<Vec<_>>());
        let mut groups: BTreeMap<u64, Vec<(usize, Claim)>> = BTreeMap::new();
        for (k, c) in valid {
            match found.get(&c.tx) {
                Some(n) => groups.entry(*n).or_default().push((k, c)),
                None => emit(k, Answer::unknown("no source shows this transaction in a block")),
            }
        }
        let (groups, next) = (Vec::from_iter(groups), AtomicUsize::new(0));
        std::thread::scope(|s| {
            for _ in 0..self.workers.max(1) {
                s.spawn(|| {
                    while let Some((n, list)) = groups.get(next.fetch_add(1, Ordering::Relaxed)) {
                        let answers = catch_unwind(AssertUnwindSafe(|| self.group(*n, list)))
                            .unwrap_or_else(|_| vec![Answer::unknown("internal error"); list.len()]);
                        for ((k, _), a) in list.iter().zip(answers) {
                            emit(*k, a);
                        }
                    }
                });
            }
        });
    }
}

/// Collects answers and prints them in claim order, each as soon as all earlier ones are out.
pub struct Printer<'a> {
    ids: Vec<String>,
    state: Mutex<(usize, Vec<Option<Answer>>)>,
    out: &'a (dyn Fn(&str) + Sync),
}

impl<'a> Printer<'a> {
    pub fn new(ids: Vec<String>, out: &'a (dyn Fn(&str) + Sync)) -> Printer<'a> {
        Printer { state: Mutex::new((0, vec![None; ids.len()])), ids, out }
    }

    pub fn put(&self, k: usize, a: Answer) {
        let mut g = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let (next, slots) = &mut *g;
        if let Some(s) = slots.get_mut(k) {
            s.get_or_insert(a);
        }
        while let Some(Some(a)) = slots.get(*next) {
            (self.out)(
                &json!({"id": self.ids[*next], "verdict": a.verdict.name(), "reason": a.reason, "payment_id": a.payment_id})
                    .to_string(),
            );
            *next += 1;
        }
    }
}
