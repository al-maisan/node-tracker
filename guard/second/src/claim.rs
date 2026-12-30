//! Claims: strict parsing, and judging one claim against a verified block.
use crate::block::Block;
use crate::codec::{decimal, fixed, to_hex};
use crate::{Addr, Res, H256};
use serde::de::IgnoredAny;
use serde::{Deserialize, Deserializer};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Verdict {
    Proven,
    NotYet,
    False,
    CannotTell,
}

impl Verdict {
    pub fn name(self) -> &'static str {
        match self {
            Verdict::Proven => "PROVEN",
            Verdict::NotYet => "NOT_YET",
            Verdict::False => "FALSE",
            Verdict::CannotTell => "CANNOT_TELL",
        }
    }
}

#[derive(Clone, Debug, PartialEq)]
pub struct Answer {
    pub verdict: Verdict,
    pub reason: String,
    /// Set only for PROVEN.
    pub payment_id: String,
}

impl Answer {
    pub fn new(verdict: Verdict, reason: impl Into<String>) -> Answer {
        Answer { verdict, reason: reason.into(), payment_id: String::new() }
    }

    pub fn unknown(reason: impl Into<String>) -> Answer {
        Answer::new(Verdict::CannotTell, reason)
    }
}

#[derive(Clone, Debug, PartialEq)]
pub enum Asset {
    Eth,
    /// Token contract and block-wide log index.
    Token(Addr, u64),
}

#[derive(Clone, Debug)]
pub struct Claim {
    pub id: String,
    pub chain_id: u64,
    pub asset: Asset,
    pub tx: H256,
    pub from: Option<Addr>,
    pub to: Addr,
    pub amount: H256,
}

/// Accepts a present, non-null value; null is a malformed claim, not an absent field.
fn some<'de, D: Deserializer<'de>, T: Deserialize<'de>>(d: D) -> Result<Option<T>, D::Error> {
    T::deserialize(d).map(Some)
}

/// Serde rejects unknown keys and repeats of any key listed here.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ClaimJ {
    id: String,
    chain_id: u64,
    asset: String,
    tx_hash: String,
    #[serde(default, deserialize_with = "some")]
    log_index: Option<u64>,
    #[serde(default, deserialize_with = "some")]
    from: Option<String>,
    to: String,
    amount: String,
    #[serde(default, rename = "kind")]
    _kind: IgnoredAny,
    #[serde(default, rename = "block")]
    _block: IgnoredAny,
    #[serde(default, rename = "day")]
    _day: IgnoredAny,
    #[serde(default, rename = "expect")]
    _expect: IgnoredAny,
    #[serde(default, rename = "reason")]
    _reason: IgnoredAny,
}

/// Logs ETH movements since Glamsterdam (EIP-7708). It is not a token contract.
const ETH_LOGGER: Addr = {
    let mut a = [0xff; 20];
    a[19] = 0xfe;
    a
};

impl Claim {
    /// Parses one line. On failure returns the id, if one can be read, and the reason.
    pub fn parse(line: &[u8]) -> Result<Claim, (String, String)> {
        Self::strict(line).map_err(|e| {
            let v: Option<serde_json::Value> = serde_json::from_slice(line).ok();
            let id = v.as_ref().and_then(|v| v.get("id")).and_then(|i| i.as_str()).unwrap_or_default();
            (id.to_string(), format!("invalid claim: {e}"))
        })
    }

    fn strict(line: &[u8]) -> Res<Claim> {
        // Serde would also read a struct from a JSON array.
        if line.iter().find(|b| !b.is_ascii_whitespace()) != Some(&b'{') {
            return Err("not a JSON object".into());
        }
        let j: ClaimJ = serde_json::from_slice(line).map_err(|e| e.to_string())?;
        if j.id.is_empty() {
            return Err("empty id".into());
        }
        let asset = match (j.asset.as_str(), j.log_index) {
            ("ETH", None) => Asset::Eth,
            ("ETH", Some(_)) => return Err("log_index is not allowed for ETH".into()),
            (_, None) => return Err("log_index is required for a token".into()),
            (a, Some(i)) => Asset::Token(fixed(a).map_err(|e| format!("asset: {e}"))?, i),
        };
        Ok(Claim {
            asset,
            tx: fixed(&j.tx_hash).map_err(|e| format!("tx_hash: {e}"))?,
            from: j.from.as_deref().map(fixed).transpose().map_err(|e| format!("from: {e}"))?,
            to: fixed(&j.to).map_err(|e| format!("to: {e}"))?,
            amount: decimal(&j.amount).map_err(|e| format!("amount: {e}"))?,
            id: j.id,
            chain_id: j.chain_id,
        })
    }

    /// Reasons to refuse the claim before looking at any evidence.
    pub fn precheck(&self, chain_id: u64) -> Res<()> {
        if self.chain_id != chain_id {
            return Err(format!("chain {} is not the verified chain {chain_id}", self.chain_id));
        }
        if self.amount == [0; 32] {
            return Err("a zero amount is not a payment".into());
        }
        if matches!(self.asset, Asset::Token(a, _) if a == ETH_LOGGER) {
            return Err("this address logs ETH movements and is not a token".into());
        }
        Ok(())
    }

    /// Judges the claim against transaction `i` of a verified, final block.
    pub fn judge(&self, b: &Block, i: usize) -> Answer {
        let no = |why: &str| Answer::new(Verdict::False, why);
        let (Some(tx), Some(receipt)) = (b.body.txs.get(i), b.receipts.get(i)) else {
            return Answer::unknown("transaction is missing from the block");
        };
        if !receipt.ok {
            return no("the transaction failed");
        }
        let place = match self.asset {
            Asset::Token(token, index) => {
                let at = index.checked_sub(receipt.first_log);
                let at = at.and_then(|n| usize::try_from(n).ok()).filter(|n| *n < receipt.logs.len());
                let Some(at) = at else { return no("the transaction has no log at that index") };
                let log = &receipt.logs[at];
                let Some(t) = &log.transfer else { return no("the log is not an ERC-20 transfer") };
                if log.address != token {
                    return no("another contract emitted the log");
                }
                if t.to != self.to {
                    return no("the transfer went to another address");
                }
                if t.amount != self.amount {
                    return no("the transfer has another amount");
                }
                if self.from.is_some_and(|f| f != t.from) {
                    return no("the transfer came from another address");
                }
                format!("log:{at}")
            }
            Asset::Eth => {
                let differs = if tx.to != Some(self.to) {
                    Some("another recipient")
                } else if tx.value != self.amount {
                    Some("another amount")
                } else {
                    match self.from.map(|f| tx.sender().map(|s| s == f)) {
                        Some(Err(e)) => return Answer::unknown(e),
                        Some(Ok(false)) => Some("another sender"),
                        _ => None,
                    }
                };
                match differs {
                    Some(what) if b.plain(i) => return no(&format!("the transaction is a plain ETH transfer with {what}")),
                    Some(what) => {
                        return Answer::unknown(format!(
                            "the transaction itself has {what}; ETH moved inside contract calls is not checked"
                        ))
                    }
                    None => "eth".into(),
                }
            }
        };
        Answer {
            verdict: Verdict::Proven,
            reason: format!("paid in finalized block {}", b.body.header.number),
            payment_id: format!("{}:{}:{place}", self.chain_id, to_hex(&tx.hash)),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const GOOD: &str = r#"{"id":"a","chain_id":1,"asset":"0x00000000000000000000000000000000000000aA","tx_hash":"0x1111111111111111111111111111111111111111111111111111111111111111","log_index":3,"to":"0x2222222222222222222222222222222222222222","amount":"5","kind":"x","block":1,"day":"d","expect":["PROVEN"],"reason":null}"#;

    #[test]
    fn strict_claims() {
        let c = Claim::parse(GOOD.as_bytes()).unwrap();
        assert!(matches!(c.asset, Asset::Token(a, 3) if a[19] == 0xaa) && c.from.is_none());
        let with_from = r#""log_index":3,"from":"0x3333333333333333333333333333333333333333""#;
        assert!(Claim::parse(GOOD.replace(r#""log_index":3"#, with_from).as_bytes()).unwrap().from.is_some());
        for (a, b) in [
            (r#""kind""#, r#""tx_type""#),
            (r#""kind":"x""#, r#""to":"0x2222222222222222222222222222222222222222""#),
            (r#""kind":"x""#, r#""day":1"#),
            (r#""kind":"x""#, r#""\u0061mount":"6""#),
            (r#""log_index":3"#, r#""log_index":-3"#),
            (r#""log_index":3"#, r#""log_index":3.0"#),
            (r#""log_index":3"#, r#""log_index":"3""#),
            (r#""log_index":3"#, r#""log_index":null"#),
            (r#""log_index":3,"#, ""),
            (r#""log_index":3"#, r#""log_index":3,"from":null"#),
            (r#""log_index":3"#, r#""log_index":18446744073709551616"#),
            (r#""chain_id":1"#, r#""chain_id":"1""#),
            (r#""chain_id":1,"#, ""),
            (r#""amount":"5""#, r#""amount":5"#),
            (r#""amount":"5""#, r#""amount":"-5""#),
            (r#""amount":"5""#, r#""amount":"05""#),
            (r#""amount":"5""#, r#""amount":"5.0""#),
            (r#""amount":"5""#, r#""amount":" 5""#),
            ("0x22", "0X22"),
            ("0x2222", "0x22"),
            ("0x1111", "1111"),
            (r#""0x00000000000000000000000000000000000000aA""#, r#""ETH""#),
            (r#""0x00000000000000000000000000000000000000aA""#, r#""eth""#),
            (r#""id":"a""#, r#""id":"""#),
            (r#""id":"a""#, r#""id":1"#),
            (r#"null}"#, r#"null} x"#),
        ] {
            let bad = GOOD.replacen(a, b, 1);
            assert_ne!(bad, GOOD);
            assert!(Claim::parse(bad.as_bytes()).is_err(), "{a} -> {b}");
        }
        for bad in ["", "[]", "null", "{", r#"["a",1,"ETH"]"#, "\u{feff}{}"] {
            assert!(Claim::parse(bad.as_bytes()).is_err());
        }
        assert_eq!(Claim::parse(GOOD.replace("\"5\"", "\"x\"").as_bytes()).unwrap_err().0, "a");
    }

    #[test]
    fn prechecks() {
        let c = |a: &str, b: &str| Claim::parse(GOOD.replace(a, b).as_bytes()).unwrap().precheck(1);
        assert!(c("", "").is_ok());
        assert!(c("\"5\"", "\"0\"").is_err());
        assert!(c("\"chain_id\":1", "\"chain_id\":2").is_err());
        assert!(c("0x00000000000000000000000000000000000000aA", "0xFfffffffffffffffffffffffffffffffffffffFE").is_err());
    }
}
