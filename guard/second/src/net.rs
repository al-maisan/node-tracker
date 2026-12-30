//! Network parameters and fork rules.
use crate::codec::fixed;
use crate::{Res, H256};
use serde::Deserialize;

/// Known forks in order; the index is the fork's rank.
const ORDER: [&str; 10] =
    ["phase0", "altair", "bellatrix", "capella", "deneb", "electra", "fulu", "gloas", "heze", "izar"];
pub const CAPELLA: usize = 3;
pub const DENEB: usize = 4;
pub const ELECTRA: usize = 5;
pub const GLOAS: usize = 7;

pub const MAINNET: &str = r#"{"name":"mainnet","chain_id":1,"genesis_time":1606824023,
"genesis_validators_root":"0x4b363db94e286120d76eb905340fdd4e54bfe9f06bf33ff6cf5ad27f511bfe95",
"seconds_per_slot":12,"slots_per_epoch":32,"epochs_per_sync_committee_period":256,"forks":[
{"name":"phase0","epoch":0,"version":"0x00000000"},{"name":"altair","epoch":74240,"version":"0x01000000"},
{"name":"bellatrix","epoch":144896,"version":"0x02000000"},{"name":"capella","epoch":194048,"version":"0x03000000"},
{"name":"deneb","epoch":269568,"version":"0x04000000"},{"name":"electra","epoch":364032,"version":"0x05000000"},
{"name":"fulu","epoch":411392,"version":"0x06000000"},{"name":"gloas","epoch":505600,"version":"0x07000000"}]}"#;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ForkJ {
    name: String,
    epoch: u64,
    version: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct NetJ {
    name: String,
    chain_id: u64,
    genesis_time: u64,
    genesis_validators_root: String,
    seconds_per_slot: u64,
    slots_per_epoch: u64,
    epochs_per_sync_committee_period: u64,
    forks: Vec<ForkJ>,
}

struct Fork {
    rank: usize,
    epoch: u64,
    version: [u8; 4],
}

pub struct Net {
    pub name: String,
    pub chain_id: u64,
    pub genesis_time: u64,
    pub genesis_validators_root: H256,
    pub seconds_per_slot: u64,
    pub slots_per_epoch: u64,
    slots_per_period: u64,
    forks: Vec<Fork>,
}

impl Net {
    pub fn parse(json: &str) -> Res<Net> {
        let j: NetJ = serde_json::from_str(json).map_err(|e| format!("network file: {e}"))?;
        let slots_per_period = j.slots_per_epoch.checked_mul(j.epochs_per_sync_committee_period).unwrap_or(0);
        if j.seconds_per_slot == 0 || slots_per_period == 0 || slots_per_period > 1 << 32 || j.seconds_per_slot > 1 << 16 {
            return Err("network file: slot settings out of range".into());
        }
        let mut forks = Vec::new();
        for f in &j.forks {
            let name = f.name.to_ascii_lowercase();
            let name = if name == "genesis" { "phase0" } else { &name };
            let rank = ORDER.iter().position(|n| *n == name).ok_or(format!("network file: unknown fork {:?}", f.name))?;
            forks.push(Fork { rank, epoch: f.epoch, version: fixed(&f.version)? });
        }
        forks.sort_by_key(|f| f.rank);
        if forks.windows(2).any(|w| w[0].rank == w[1].rank || w[0].epoch > w[1].epoch) {
            return Err("network file: forks repeated or out of order".into());
        }
        if forks.first().is_none_or(|f| f.epoch != 0) {
            return Err("network file: no fork at epoch 0".into());
        }
        Ok(Net {
            name: j.name,
            chain_id: j.chain_id,
            genesis_time: j.genesis_time,
            genesis_validators_root: fixed(&j.genesis_validators_root)?,
            seconds_per_slot: j.seconds_per_slot,
            slots_per_epoch: j.slots_per_epoch,
            slots_per_period,
            forks,
        })
    }

    fn fork(&self, slot: u64) -> &Fork {
        let epoch = slot / self.slots_per_epoch;
        self.forks.iter().rev().find(|f| f.epoch <= epoch).unwrap_or(&self.forks[0])
    }

    /// Rank of the fork active at `slot`; compare with the constants above.
    pub fn rank(&self, slot: u64) -> usize {
        self.fork(slot).rank
    }

    pub fn version(&self, slot: u64) -> [u8; 4] {
        self.fork(slot).version
    }

    pub fn period(&self, slot: u64) -> u64 {
        slot / self.slots_per_period
    }

    /// Slot at a Unix time; 0 before genesis.
    pub fn slot_at(&self, unix: u64) -> u64 {
        unix.saturating_sub(self.genesis_time) / self.seconds_per_slot
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mainnet_forks() {
        let n = Net::parse(MAINNET).unwrap();
        assert_eq!(n.version(505600 * 32 - 1), [6, 0, 0, 0]);
        assert_eq!(n.version(505600 * 32), [7, 0, 0, 0]);
        assert_eq!(n.rank(364032 * 32), ELECTRA);
        assert_eq!(n.rank(0), 0);
        assert_eq!(n.period(8192), 1);
    }

    #[test]
    fn bad_files() {
        for (a, b) in [("\"fulu\"", "\"what\""), ("411392", "1"), ("\"seconds_per_slot\":12", "\"seconds_per_slot\":0"),
            ("\"chain_id\":1", "\"chain_id\":1,\"x\":2"), ("\"fulu\"", "\"gloas\""), ("\"epoch\":0", "\"epoch\":1")] {
            assert!(Net::parse(&MAINNET.replacen(a, b, 1)).is_err(), "{a} -> {b}");
        }
    }
}
