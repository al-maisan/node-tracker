//! Execution block evidence: header hash, transactions trie, receipts trie.
use crate::codec::{be_u64, data, fixed, keccak, pad32, quantity, quantity_u64, rlp_list, rlp_str};
use crate::{trie, Addr, Res, H256};
use k256::ecdsa::{RecoveryId, Signature, VerifyingKey};
use serde::Deserialize;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HeaderJ {
    hash: String,
    parent_hash: String,
    sha3_uncles: String,
    miner: String,
    state_root: String,
    transactions_root: String,
    receipts_root: String,
    logs_bloom: String,
    difficulty: String,
    number: String,
    gas_limit: String,
    gas_used: String,
    timestamp: String,
    extra_data: String,
    mix_hash: String,
    nonce: String,
    base_fee_per_gas: Option<String>,
    withdrawals_root: Option<String>,
    blob_gas_used: Option<String>,
    excess_blob_gas: Option<String>,
    parent_beacon_block_root: Option<String>,
    requests_hash: Option<String>,
    block_access_list_hash: Option<String>,
    slot_number: Option<String>,
}

#[derive(Clone, Debug)]
pub struct Header {
    pub number: u64,
    pub hash: H256,
    pub parent: H256,
    pub state_root: H256,
    tx_root: H256,
    receipts_root: H256,
    pub time: u64,
    /// Block of the Glamsterdam rules or later.
    glamsterdam: bool,
}

fn put_fixed<const N: usize>(out: &mut Vec<u8>, s: &str) -> Res<[u8; N]> {
    let v = fixed::<N>(s)?;
    rlp_str(out, &v);
    Ok(v)
}

fn put_qty(out: &mut Vec<u8>, s: &str) -> Res<()> {
    rlp_str(out, &quantity(s)?);
    Ok(())
}

impl HeaderJ {
    /// Encodes the header and requires its keccak to be the hash it claims.
    pub fn verify(&self) -> Res<Header> {
        let mut p = Vec::with_capacity(700);
        let parent = put_fixed(&mut p, &self.parent_hash)?;
        put_fixed::<32>(&mut p, &self.sha3_uncles)?;
        put_fixed::<20>(&mut p, &self.miner)?;
        let state_root = put_fixed(&mut p, &self.state_root)?;
        let tx_root = put_fixed(&mut p, &self.transactions_root)?;
        let receipts_root = put_fixed(&mut p, &self.receipts_root)?;
        put_fixed::<256>(&mut p, &self.logs_bloom)?;
        for q in [&self.difficulty, &self.number, &self.gas_limit, &self.gas_used, &self.timestamp] {
            put_qty(&mut p, q)?;
        }
        rlp_str(&mut p, &data(&self.extra_data)?);
        put_fixed::<32>(&mut p, &self.mix_hash)?;
        put_fixed::<8>(&mut p, &self.nonce)?;
        // Fields added by later forks: each needs all earlier ones; the hash check catches any gap.
        let later = [
            (&self.base_fee_per_gas, true),
            (&self.withdrawals_root, false),
            (&self.blob_gas_used, true),
            (&self.excess_blob_gas, true),
            (&self.parent_beacon_block_root, false),
            (&self.requests_hash, false),
            (&self.block_access_list_hash, false),
            (&self.slot_number, true),
        ];
        for (field, is_qty) in later {
            match (field, is_qty) {
                (Some(v), true) => put_qty(&mut p, v)?,
                (Some(v), false) => drop(put_fixed::<32>(&mut p, v)?),
                (None, _) => break,
            }
        }
        let hash = keccak(&rlp_list(&p));
        if hash != fixed(&self.hash)? {
            return Err("header does not match its hash".into());
        }
        Ok(Header {
            number: quantity_u64(&self.number)?,
            hash,
            parent,
            state_root,
            tx_root,
            receipts_root,
            time: quantity_u64(&self.timestamp)?,
            glamsterdam: self.block_access_list_hash.is_some(),
        })
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct AccessJ {
    address: String,
    storage_keys: Vec<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct AuthJ {
    chain_id: String,
    address: String,
    nonce: String,
    y_parity: String,
    r: String,
    s: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TxJ {
    #[serde(rename = "type")]
    kind: Option<String>,
    chain_id: Option<String>,
    nonce: String,
    gas_price: Option<String>,
    max_priority_fee_per_gas: Option<String>,
    max_fee_per_gas: Option<String>,
    gas: String,
    to: Option<String>,
    value: String,
    input: String,
    access_list: Option<Vec<AccessJ>>,
    max_fee_per_blob_gas: Option<String>,
    blob_versioned_hashes: Option<Vec<String>>,
    authorization_list: Option<Vec<AuthJ>>,
    v: Option<String>,
    y_parity: Option<String>,
    r: String,
    s: String,
}

#[derive(Deserialize)]
pub struct BlockJ {
    #[serde(flatten)]
    header: HeaderJ,
    transactions: Vec<TxJ>,
}

#[derive(Clone, Debug)]
pub struct Tx {
    pub hash: H256,
    kind: u8,
    pub to: Option<Addr>,
    pub value: H256,
    /// No calldata and no access list.
    bare: bool,
    sighash: H256,
    odd: bool,
    r: H256,
    s: H256,
}

fn need(v: &Option<String>) -> Res<&str> {
    v.as_deref().ok_or_else(|| "missing transaction field".into())
}

impl TxJ {
    pub(crate) fn encode(&self) -> Res<(Vec<u8>, Tx)> {
        let kind = self.kind.as_deref().map_or(Ok(0), quantity_u64)?;
        let kind = u8::try_from(kind).ok().filter(|k| *k <= 4).ok_or("unknown transaction type")?;
        let mut p = Vec::with_capacity(256);
        if kind > 0 {
            put_qty(&mut p, need(&self.chain_id)?)?;
        }
        put_qty(&mut p, &self.nonce)?;
        if kind >= 2 {
            put_qty(&mut p, need(&self.max_priority_fee_per_gas)?)?;
            put_qty(&mut p, need(&self.max_fee_per_gas)?)?;
        } else {
            put_qty(&mut p, need(&self.gas_price)?)?;
        }
        put_qty(&mut p, &self.gas)?;
        let to = match &self.to {
            Some(a) => Some(put_fixed(&mut p, a)?),
            None => {
                rlp_str(&mut p, &[]);
                None
            }
        };
        let value = quantity(&self.value)?;
        rlp_str(&mut p, &value);
        let input = data(&self.input)?;
        rlp_str(&mut p, &input);
        let mut bare = input.is_empty();
        if kind > 0 {
            let mut list = Vec::new();
            for a in self.access_list.as_ref().ok_or("missing access list")? {
                let (mut entry, mut keys) = (Vec::new(), Vec::new());
                put_fixed::<20>(&mut entry, &a.address)?;
                for k in &a.storage_keys {
                    put_fixed::<32>(&mut keys, k)?;
                }
                entry.extend(rlp_list(&keys));
                list.extend(rlp_list(&entry));
            }
            bare &= list.is_empty();
            p.extend(rlp_list(&list));
        }
        if kind == 3 {
            put_qty(&mut p, need(&self.max_fee_per_blob_gas)?)?;
            let mut list = Vec::new();
            for h in self.blob_versioned_hashes.as_ref().ok_or("missing blob hashes")? {
                put_fixed::<32>(&mut list, h)?;
            }
            p.extend(rlp_list(&list));
        }
        if kind == 4 {
            let mut list = Vec::new();
            for a in self.authorization_list.as_ref().ok_or("missing authorization list")? {
                let mut entry = Vec::new();
                put_qty(&mut entry, &a.chain_id)?;
                put_fixed::<20>(&mut entry, &a.address)?;
                for q in [&a.nonce, &a.y_parity, &a.r, &a.s] {
                    put_qty(&mut entry, q)?;
                }
                list.extend(rlp_list(&entry));
            }
            p.extend(rlp_list(&list));
        }
        let wrap = |p: &[u8]| {
            let body = rlp_list(p);
            if kind == 0 { body } else { [&[kind][..], &body].concat() }
        };
        let (r, s) = (quantity(&self.r)?, quantity(&self.s)?);
        let v = quantity(if kind == 0 { need(&self.v)? } else { self.y_parity.as_deref().map_or_else(|| need(&self.v), Ok)? })?;
        let num = if kind == 0 { be_u64(&v)? } else { be_u64(&v)?.saturating_add(27) };
        let mut unsigned = p.clone();
        if num >= 35 {
            rlp_str(&mut unsigned, &quantity(&format!("{:#x}", (num - 35) / 2))?);
            unsigned.extend([0x80, 0x80]);
        }
        for part in [&v, &r, &s] {
            rlp_str(&mut p, part);
        }
        let enc = wrap(&p);
        let tx = Tx {
            hash: keccak(&enc),
            kind,
            to,
            value: pad32(&value)?,
            bare,
            sighash: keccak(&wrap(&unsigned)),
            // v is 27 or 28 without a chain id, else 35 or 36 plus twice the chain id.
            odd: num % 2 == 0,
            r: pad32(&r)?,
            s: pad32(&s)?,
        };
        Ok((enc, tx))
    }
}

impl Tx {
    /// Recovers the sender from the signature.
    pub fn sender(&self) -> Res<Addr> {
        let err = |_| "sender signature does not recover".to_string();
        let sig = Signature::from_scalars(self.r, self.s).map_err(err)?;
        let key = VerifyingKey::recover_from_prehash(&self.sighash, &sig, RecoveryId::new(self.odd, false)).map_err(err)?;
        let hash = keccak(&key.to_encoded_point(false).as_bytes()[1..]);
        let mut out = [0; 20];
        out.copy_from_slice(&hash[12..]);
        Ok(out)
    }
}

#[derive(Deserialize)]
struct LogJ {
    address: String,
    topics: Vec<String>,
    data: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ReceiptJ {
    #[serde(rename = "type")]
    kind: Option<String>,
    status: Option<String>,
    cumulative_gas_used: String,
    logs_bloom: String,
    logs: Vec<LogJ>,
}

/// An ERC-20 Transfer log.
#[derive(Clone, Debug, PartialEq)]
pub struct Transfer {
    pub from: Addr,
    pub to: Addr,
    pub amount: H256,
}

#[derive(Clone, Debug)]
pub struct Log {
    pub address: Addr,
    /// Set only for a well-formed ERC-20 Transfer.
    pub transfer: Option<Transfer>,
}

#[derive(Clone, Debug)]
pub struct Receipt {
    pub ok: bool,
    gas: u64,
    /// Block-wide index of the first log.
    pub first_log: u64,
    pub logs: Vec<Log>,
}

/// keccak256("Transfer(address,address,uint256)")
const TRANSFER: H256 = [
    0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa, 0x95, 0x2b, 0xa7, 0xf1,
    0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef,
];

fn topic_address(t: &H256) -> Option<Addr> {
    let (pad, addr) = t.split_at(12);
    if pad.iter().any(|b| *b != 0) {
        return None;
    }
    addr.try_into().ok()
}

fn transfer(topics: &[H256], data: &[u8]) -> Option<Transfer> {
    let [TRANSFER, from, to] = topics else { return None };
    Some(Transfer { from: topic_address(from)?, to: topic_address(to)?, amount: data.try_into().ok()? })
}

/// Encodes a receipt; returns it with status, cumulative gas and logs.
pub(crate) fn receipt(j: &ReceiptJ, kind: u8) -> Res<(Vec<u8>, bool, u64, Vec<Log>)> {
    if j.kind.as_deref().map_or(Ok(0), quantity_u64)? != u64::from(kind) {
        return Err("receipt type differs from its transaction".into());
    }
    let status = quantity_u64(j.status.as_deref().ok_or("receipt without status")?)?;
    if status > 1 {
        return Err("bad receipt status".into());
    }
    let mut p = Vec::with_capacity(512);
    rlp_str(&mut p, if status == 1 { &[1] } else { &[] });
    put_qty(&mut p, &j.cumulative_gas_used)?;
    put_fixed::<256>(&mut p, &j.logs_bloom)?;
    let (mut enc, mut logs) = (Vec::new(), Vec::new());
    for l in &j.logs {
        let (mut e, mut t) = (Vec::new(), Vec::new());
        let address = put_fixed(&mut e, &l.address)?;
        let topics: Vec<H256> = l.topics.iter().map(|x| put_fixed(&mut t, x)).collect::<Res<_>>()?;
        e.extend(rlp_list(&t));
        let body = data(&l.data)?;
        rlp_str(&mut e, &body);
        enc.extend(rlp_list(&e));
        logs.push(Log { address, transfer: transfer(&topics, &body) });
    }
    p.extend(rlp_list(&enc));
    let body = rlp_list(&p);
    let enc = if kind == 0 { body } else { [&[kind][..], &body].concat() };
    Ok((enc, status == 1, quantity_u64(&j.cumulative_gas_used)?, logs))
}

/// A header with its verified transactions.
pub struct Body {
    pub header: Header,
    pub txs: Vec<Tx>,
}

/// A block whose header hash and both tries were recomputed.
pub struct Block {
    pub body: Body,
    pub receipts: Vec<Receipt>,
}

impl BlockJ {
    pub fn verify(&self) -> Res<Body> {
        let header = self.header.verify()?;
        let mut enc = Vec::with_capacity(self.transactions.len());
        let mut txs = Vec::with_capacity(self.transactions.len());
        for t in &self.transactions {
            let (e, tx) = t.encode()?;
            enc.push(e);
            txs.push(tx);
        }
        if trie::list_root(&enc) != header.tx_root {
            return Err("transactions do not match the header".into());
        }
        Ok(Body { header, txs })
    }
}

impl Body {
    /// Checks the block's receipts against the header.
    pub fn receipts(&self, list: &[ReceiptJ]) -> Res<Vec<Receipt>> {
        if list.len() != self.txs.len() {
            return Err("receipt count differs from the transaction count".into());
        }
        let (mut enc, mut out) = (Vec::with_capacity(list.len()), Vec::with_capacity(list.len()));
        let (mut first_log, mut before) = (0, 0);
        for (j, tx) in list.iter().zip(&self.txs) {
            let (e, ok, total, logs) = receipt(j, tx.kind)?;
            enc.push(e);
            let next = first_log + logs.len() as u64;
            out.push(Receipt { ok, gas: total.checked_sub(before).ok_or("gas counter goes down")?, first_log, logs });
            (first_log, before) = (next, total);
        }
        if trie::list_root(&enc) != self.header.receipts_root {
            return Err("receipts do not match the header".into());
        }
        Ok(out)
    }
}

impl Block {
    /// True if transaction `i` certainly ran no code: a bare call costing exactly the 21000 base gas.
    /// Any value-moving call costs more than refunds give back. Not usable since Glamsterdam, which
    /// changed the base gas.
    pub fn plain(&self, i: usize) -> bool {
        let t = &self.body.txs[i];
        !self.body.header.glamsterdam && t.kind <= 2 && t.bare && t.to.is_some() && self.receipts[i].gas == 21000
    }
}
