//! Beacon light client, following the consensus-specs sync protocol, strict mode:
//! every step needs 2/3 of the sync committee and finality. There is no forced update.
use crate::codec::{data, decimal, fixed};
use crate::http::{Fail, Sources};
use crate::net::{Net, CAPELLA, DENEB, ELECTRA, GLOAS};
use crate::ssz::{check_branch, chunks, merkleize, pair, u64_leaf};
use crate::{Res, H256};
use blst::min_pk::{PublicKey, Signature};
use blst::BLST_ERROR;
use serde::Deserialize;
use std::collections::BTreeMap;

const COMMITTEE: usize = 512;
const DST: &[u8] = b"BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_";
const DOMAIN_SYNC_COMMITTEE: [u8; 4] = [7, 0, 0, 0];
const EXECUTION_PAYLOAD_GINDEX: u64 = 25;

#[derive(Deserialize)]
struct BeaconJ {
    slot: String,
    proposer_index: String,
    parent_root: String,
    state_root: String,
    body_root: String,
}

#[derive(Deserialize)]
struct ExecutionJ {
    parent_hash: String,
    fee_recipient: String,
    state_root: String,
    receipts_root: String,
    logs_bloom: String,
    prev_randao: String,
    block_number: String,
    gas_limit: String,
    gas_used: String,
    timestamp: String,
    extra_data: String,
    base_fee_per_gas: String,
    block_hash: String,
    transactions_root: String,
    withdrawals_root: String,
    blob_gas_used: Option<String>,
    excess_blob_gas: Option<String>,
}

#[derive(Deserialize)]
struct HeaderJ {
    beacon: BeaconJ,
    execution: Option<ExecutionJ>,
    execution_block_hash: Option<String>,
    execution_branch: Option<Vec<String>>,
}

#[derive(Deserialize)]
struct CommitteeJ {
    pubkeys: Vec<String>,
    aggregate_pubkey: String,
}

#[derive(Deserialize)]
struct BootstrapJ {
    header: HeaderJ,
    current_sync_committee: CommitteeJ,
    current_sync_committee_branch: Vec<String>,
}

#[derive(Deserialize)]
struct AggregateJ {
    sync_committee_bits: String,
    sync_committee_signature: String,
}

/// A light client update; a finality update is one without the next committee.
#[derive(Deserialize)]
pub struct UpdateJ {
    attested_header: HeaderJ,
    next_sync_committee: Option<CommitteeJ>,
    next_sync_committee_branch: Option<Vec<String>>,
    finalized_header: HeaderJ,
    finality_branch: Vec<String>,
    sync_aggregate: AggregateJ,
    signature_slot: String,
}

#[derive(Deserialize)]
struct Data<T> {
    data: T,
}

fn uint(s: &str) -> Res<u64> {
    let v = decimal(s)?;
    if v[..24] != [0; 24] {
        return Err("number over 64 bits".into());
    }
    crate::codec::be_u64(&v[24..])
}

fn branch(b: &[String]) -> Res<Vec<H256>> {
    if b.len() > 64 {
        return Err("branch too long".into());
    }
    b.iter().map(|s| fixed(s)).collect()
}

struct Header {
    slot: u64,
    root: H256,
    state_root: H256,
    /// The execution block hash this beacon block proves.
    block_hash: H256,
}

fn execution_root(e: &ExecutionJ, deneb: bool) -> Res<H256> {
    let mut fee = [0; 32];
    fee[..20].copy_from_slice(&fixed::<20>(&e.fee_recipient)?);
    let extra = data(&e.extra_data)?;
    if extra.len() > 32 {
        return Err("extra data too long".into());
    }
    let mut base_fee = decimal(&e.base_fee_per_gas)?;
    base_fee.reverse();
    let mut leaves = vec![
        fixed(&e.parent_hash)?,
        fee,
        fixed(&e.state_root)?,
        fixed(&e.receipts_root)?,
        merkleize(chunks(&fixed::<256>(&e.logs_bloom)?), 3),
        fixed(&e.prev_randao)?,
        u64_leaf(uint(&e.block_number)?),
        u64_leaf(uint(&e.gas_limit)?),
        u64_leaf(uint(&e.gas_used)?),
        u64_leaf(uint(&e.timestamp)?),
        pair(&merkleize(chunks(&extra), 0), &u64_leaf(extra.len() as u64)),
        base_fee,
        fixed(&e.block_hash)?,
        fixed(&e.transactions_root)?,
        fixed(&e.withdrawals_root)?,
    ];
    if !deneb {
        return Ok(merkleize(leaves, 4));
    }
    let blob = |v: &Option<String>| uint(v.as_deref().ok_or("missing blob gas field")?).map(u64_leaf);
    leaves.push(blob(&e.blob_gas_used)?);
    leaves.push(blob(&e.excess_blob_gas)?);
    Ok(merkleize(leaves, 5))
}

/// Checks a light client header's execution proof and hashes its beacon header.
fn header(net: &Net, h: &HeaderJ) -> Res<Header> {
    let b = &h.beacon;
    let slot = uint(&b.slot)?;
    let (state_root, body_root) = (fixed(&b.state_root)?, fixed(&b.body_root)?);
    let leaves = vec![u64_leaf(slot), u64_leaf(uint(&b.proposer_index)?), fixed(&b.parent_root)?, state_root, body_root];
    let rank = net.rank(slot);
    let br = branch(h.execution_branch.as_deref().unwrap_or_default())?;
    let block_hash = match (&h.execution_block_hash, &h.execution) {
        _ if rank < CAPELLA => return Err("header predates Capella and proves no execution block".into()),
        // Gloas format; it may also carry an upgraded pre-Gloas header.
        (Some(hash), None) => {
            let gindex = match rank {
                GLOAS.. => 2856,
                DENEB.. => 812,
                _ => 412,
            };
            let hash = fixed(hash)?;
            check_branch(hash, &br, gindex, &body_root).map_err(|e| format!("execution proof: {e}"))?;
            hash
        }
        (None, Some(e)) if rank < GLOAS => {
            let leaf = execution_root(e, rank >= DENEB)?;
            check_branch(leaf, &br, EXECUTION_PAYLOAD_GINDEX, &body_root).map_err(|e| format!("execution proof: {e}"))?;
            fixed(&e.block_hash)?
        }
        _ => return Err("header format does not fit its fork".into()),
    };
    Ok(Header { slot, root: merkleize(leaves, 3), state_root, block_hash })
}

#[derive(Clone)]
struct Committee {
    root: H256,
    keys: Vec<PublicKey>,
}

fn committee(c: &CommitteeJ, br: &[String], gindex: u64, state_root: &H256) -> Res<Committee> {
    if c.pubkeys.len() != COMMITTEE {
        return Err("sync committee size".into());
    }
    let raw: Vec<[u8; 48]> = c.pubkeys.iter().map(|k| fixed(k)).collect::<Res<_>>()?;
    let leaf = |k: &[u8; 48]| merkleize(chunks(k), 1);
    let root = pair(&merkleize(raw.iter().map(leaf).collect(), 9), &leaf(&fixed(&c.aggregate_pubkey)?));
    check_branch(root, &branch(br)?, gindex, state_root).map_err(|e| format!("sync committee proof: {e}"))?;
    let keys = raw.iter().map(|k| PublicKey::key_validate(k).map_err(|_| "bad sync committee key".to_string()));
    Ok(Committee { root, keys: keys.collect::<Res<_>>()? })
}

/// Generalized index in the beacon state at `slot`: before Electra, since Electra, since Gloas.
fn gindex(net: &Net, slot: u64, by_fork: [u64; 3]) -> u64 {
    match net.rank(slot) {
        GLOAS.. => by_fork[2],
        ELECTRA.. => by_fork[1],
        _ => by_fork[0],
    }
}

/// The verified state: sync committees by period and every finalized execution block hash seen.
#[derive(Clone)]
pub struct Light {
    committees: BTreeMap<u64, Committee>,
    /// Finalized beacon slot to the execution block hash it proves.
    pub finalized: BTreeMap<u64, H256>,
    /// Newest slot at which the committee signed a finality statement we verified.
    pub signed_at: u64,
    /// Why the last attempt to follow the chain fell short, if it did.
    pub trouble: Option<String>,
}

impl Light {
    fn bootstrap(net: &Net, checkpoint: &H256, b: &BootstrapJ, now: u64) -> Res<Light> {
        let h = header(net, &b.header)?;
        if h.root != *checkpoint {
            return Err("bootstrap header is not the checkpoint".into());
        }
        if h.slot > now {
            return Err("checkpoint is in the future".into());
        }
        let g = gindex(net, h.slot, [54, 86, 2945]);
        let c = committee(&b.current_sync_committee, &b.current_sync_committee_branch, g, &h.state_root)?;
        Ok(Light {
            committees: BTreeMap::from([(net.period(h.slot), c)]),
            finalized: BTreeMap::from([(h.slot, h.block_hash)]),
            signed_at: 0,
            trouble: None,
        })
    }

    /// Verifies an update completely, then applies it.
    fn apply(&mut self, net: &Net, u: &UpdateJ, now: u64) -> Res<()> {
        let sig_slot = uint(&u.signature_slot)?;
        let (att, fin) = (header(net, &u.attested_header)?, header(net, &u.finalized_header)?);
        if sig_slot > now {
            return Err("update is signed in the future".into());
        }
        if !(sig_slot > att.slot && att.slot >= fin.slot) {
            return Err("update slots are out of order".into());
        }
        let g = gindex(net, att.slot, [105, 169, 735]);
        check_branch(fin.root, &branch(&u.finality_branch)?, g, &att.state_root).map_err(|e| format!("finality proof: {e}"))?;

        let next = match (&u.next_sync_committee, &u.next_sync_committee_branch) {
            (Some(c), Some(b)) => {
                let g = gindex(net, att.slot, [55, 87, 2946]);
                let c = committee(c, b, g, &att.state_root)?;
                let period = net.period(att.slot);
                if net.period(fin.slot) != period {
                    return Err("next sync committee is not finalized".into());
                }
                if self.committees.get(&(period + 1)).is_some_and(|known| known.root != c.root) {
                    return Err("next sync committee contradicts the known one".into());
                }
                Some((period + 1, c))
            }
            (None, None) => None,
            _ => return Err("next sync committee without its proof".into()),
        };

        let signers = self.committees.get(&net.period(sig_slot)).ok_or("signing committee is not known")?;
        let bits = fixed::<{ COMMITTEE / 8 }>(&u.sync_aggregate.sync_committee_bits)?;
        let keys: Vec<&PublicKey> =
            signers.keys.iter().enumerate().filter(|(i, _)| bits[i / 8] >> (i % 8) & 1 == 1).map(|(_, k)| k).collect();
        if keys.len() * 3 < COMMITTEE * 2 {
            return Err(format!("only {} of {COMMITTEE} committee members signed", keys.len()));
        }
        let mut version = [0; 32];
        version[..4].copy_from_slice(&net.version(sig_slot - 1));
        let mut domain = pair(&version, &net.genesis_validators_root);
        domain.copy_within(..28, 4);
        domain[..4].copy_from_slice(&DOMAIN_SYNC_COMMITTEE);
        let msg = pair(&att.root, &domain);
        let sig = fixed::<96>(&u.sync_aggregate.sync_committee_signature)?;
        let sig = Signature::from_bytes(&sig).map_err(|_| "malformed committee signature")?;
        if sig.fast_aggregate_verify(true, &msg, DST, &keys) != BLST_ERROR::BLST_SUCCESS {
            return Err("committee signature is invalid".into());
        }

        self.committees.extend(next);
        self.finalized.insert(fin.slot, fin.block_hash);
        self.signed_at = self.signed_at.max(sig_slot);
        Ok(())
    }

    /// Builds the client from the checkpoint and follows it to `now`, which reads the current slot.
    pub fn sync(net: &Net, beacon: &Sources, checkpoint: &H256, now: &dyn Fn() -> u64) -> Res<Light> {
        let path = format!("/eth/v1/beacon/light_client/bootstrap/{}", crate::codec::to_hex(checkpoint));
        let mut light = beacon
            .first(|i| Ok(Light::bootstrap(net, checkpoint, &beacon.get::<Data<BootstrapJ>>(i, &path)?.data, now())?))
            .map_err(|e| format!("no source proves the checkpoint: {e}"))?;
        light.advance(net, beacon, now);
        Ok(light)
    }

    fn newest_committee(&self) -> u64 {
        self.committees.last_key_value().map_or(0, |(p, _)| *p)
    }

    /// Follows the chain to `now`. On failure everything verified so far stays usable.
    pub fn advance(&mut self, net: &Net, beacon: &Sources, now: &dyn Fn() -> u64) {
        self.trouble = self.follow(net, beacon, now).err();
    }

    /// Follows committee changes up to `now`, then takes the newest finality update of all sources.
    fn follow(&mut self, net: &Net, beacon: &Sources, now: &dyn Fn() -> u64) -> Res<()> {
        let target = net.period(now());
        while self.newest_committee() < target {
            let start = self.newest_committee();
            let count = (target - start).min(32);
            let path = format!("/eth/v1/beacon/light_client/updates?start_period={start}&count={count}");
            beacon
                .first(|i| {
                    for u in beacon.get::<Vec<Data<UpdateJ>>>(i, &path)? {
                        self.apply(net, &u.data, now())?;
                    }
                    match self.newest_committee() > start {
                        true => Ok(()),
                        false => Err(Fail::from("no update for the next period")),
                    }
                })
                .map_err(|e| format!("cannot follow sync committee period {start}: {e}"))?;
        }
        // Every source is asked, because an old update is valid too and the newest one counts.
        let path = "/eth/v1/beacon/light_client/finality_update";
        let mut one = |i| {
            let u: Data<UpdateJ> = beacon.get(i, path)?;
            // Read the clock after the reply: syncing can take longer than a slot.
            Ok(self.apply(net, &u.data, now())?)
        };
        if (0..beacon.len()).filter(|i| !beacon.resting(*i) && one(*i).is_ok()).count() > 0 {
            return Ok(());
        }
        beacon.first(one).map_err(|e| format!("no valid finality update: {e}"))
    }
}
