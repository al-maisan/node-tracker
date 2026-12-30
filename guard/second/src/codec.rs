//! Hex, decimal, keccak and RLP helpers.
use crate::{Res, H256};
use sha3::{Digest, Keccak256};

pub fn keccak(data: &[u8]) -> H256 {
    Keccak256::digest(data).into()
}

fn nibble(c: u8) -> Res<u8> {
    match c {
        b'0'..=b'9' => Ok(c - b'0'),
        b'a'..=b'f' => Ok(c - b'a' + 10),
        b'A'..=b'F' => Ok(c - b'A' + 10),
        _ => Err("invalid hex digit".into()),
    }
}

/// Decodes 0x-prefixed hex bytes.
pub fn data(s: &str) -> Res<Vec<u8>> {
    let h = s.strip_prefix("0x").ok_or("hex without 0x prefix")?.as_bytes();
    if h.len() % 2 != 0 {
        return Err("odd hex length".into());
    }
    h.as_chunks::<2>().0.iter().map(|p| Ok(nibble(p[0])? << 4 | nibble(p[1])?)).collect()
}

pub fn fixed<const N: usize>(s: &str) -> Res<[u8; N]> {
    if s.len() != 2 + 2 * N {
        return Err(format!("expected {N} hex bytes"));
    }
    data(s)?.try_into().map_err(|_| format!("expected {N} hex bytes"))
}

/// Decodes a 0x quantity to big-endian bytes without leading zeros (at most 32 bytes).
pub fn quantity(s: &str) -> Res<Vec<u8>> {
    let h = s.strip_prefix("0x").ok_or("quantity without 0x prefix")?;
    if h.is_empty() {
        return Err("empty quantity".into());
    }
    let h = h.trim_start_matches('0').as_bytes();
    if h.len() > 64 {
        return Err("quantity over 256 bits".into());
    }
    let (odd, even) = h.split_at(h.len() % 2);
    let mut out = Vec::with_capacity(32);
    if let Some(c) = odd.first() {
        out.push(nibble(*c)?);
    }
    for p in even.as_chunks::<2>().0 {
        out.push(nibble(p[0])? << 4 | nibble(p[1])?);
    }
    Ok(out)
}

pub fn be_u64(b: &[u8]) -> Res<u64> {
    if b.len() > 8 {
        return Err("number over 64 bits".into());
    }
    Ok(b.iter().fold(0, |a, x| a << 8 | u64::from(*x)))
}

pub fn quantity_u64(s: &str) -> Res<u64> {
    be_u64(&quantity(s)?)
}

/// Left-pads to 32 bytes.
pub fn pad32(b: &[u8]) -> Res<H256> {
    let mut out = [0; 32];
    out.get_mut(32usize.wrapping_sub(b.len())..).ok_or("value over 256 bits")?.copy_from_slice(b);
    Ok(out)
}

/// Parses a canonical unsigned decimal (no sign, no leading zeros) into 256 bits, big-endian.
pub fn decimal(s: &str) -> Res<H256> {
    if s.is_empty() || s.len() > 78 || !s.bytes().all(|c| c.is_ascii_digit()) {
        return Err("not an unsigned decimal of at most 78 digits".into());
    }
    if s.len() > 1 && s.starts_with('0') {
        return Err("leading zero in decimal".into());
    }
    let mut out = [0u8; 32];
    for c in s.bytes() {
        let mut carry = u16::from(c - b'0');
        for b in out.iter_mut().rev() {
            let v = u16::from(*b) * 10 + carry;
            *b = (v & 0xff) as u8;
            carry = v >> 8;
        }
        if carry != 0 {
            return Err("decimal over 256 bits".into());
        }
    }
    Ok(out)
}

pub fn to_hex(b: &[u8]) -> String {
    b.iter().fold(String::from("0x"), |mut s, x| {
        s.push(char::from_digit(u32::from(x >> 4), 16).unwrap_or('0'));
        s.push(char::from_digit(u32::from(x & 15), 16).unwrap_or('0'));
        s
    })
}

fn rlp_len(out: &mut Vec<u8>, base: u8, len: usize) {
    if len < 56 {
        out.push(base + len as u8);
    } else {
        let be = len.to_be_bytes();
        let sig = &be[be.iter().take_while(|b| **b == 0).count()..];
        out.push(base + 55 + sig.len() as u8);
        out.extend_from_slice(sig);
    }
}

pub fn rlp_str(out: &mut Vec<u8>, b: &[u8]) {
    if b.len() != 1 || b[0] >= 0x80 {
        rlp_len(out, 0x80, b.len());
    }
    out.extend_from_slice(b);
}

/// Wraps an already encoded payload as a list.
pub fn rlp_list(payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(payload.len() + 9);
    rlp_len(&mut out, 0xc0, payload.len());
    out.extend_from_slice(payload);
    out
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Item<'a> {
    Str(&'a [u8]),
    List(&'a [u8]),
}

/// Decodes one canonical RLP item; returns it, its full encoding and the rest.
pub fn rlp_item(b: &[u8]) -> Res<(Item<'_>, &[u8], &[u8])> {
    let first = *b.first().ok_or("empty RLP")?;
    let (list, head, len) = match first {
        0..=0x7f => return Ok((Item::Str(&b[..1]), &b[..1], &b[1..])),
        0x80..=0xb7 => (false, 1, usize::from(first - 0x80)),
        0xc0..=0xf7 => (true, 1, usize::from(first - 0xc0)),
        _ => {
            let list = first >= 0xf8;
            let n = usize::from(first - if list { 0xf7 } else { 0xb7 });
            let raw = b.get(1..1 + n).ok_or("short RLP length")?;
            let len = be_u64(raw)?;
            if raw[0] == 0 || len < 56 {
                return Err("non-canonical RLP length".into());
            }
            (list, 1 + n, usize::try_from(len).map_err(|_| "RLP length")?)
        }
    };
    let end = head.checked_add(len).ok_or("RLP length overflow")?;
    let body = b.get(head..end).ok_or("short RLP")?;
    if !list && len == 1 && body[0] < 0x80 {
        return Err("non-canonical RLP byte".into());
    }
    Ok((if list { Item::List(body) } else { Item::Str(body) }, &b[..end], &b[end..]))
}

/// Decodes a list payload into items with their encodings.
pub fn rlp_items(mut payload: &[u8]) -> Res<Vec<(Item<'_>, &[u8])>> {
    let mut out = Vec::new();
    while !payload.is_empty() {
        let (item, raw, rest) = rlp_item(payload)?;
        out.push((item, raw));
        payload = rest;
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numbers() {
        assert_eq!(quantity("0x0").unwrap(), Vec::<u8>::new());
        assert_eq!(quantity("0x00fff").unwrap(), vec![0x0f, 0xff]);
        assert!(quantity("0x").is_err() && quantity("12").is_err() && quantity("0xg").is_err());
        assert!(quantity(&format!("0x1{}", "0".repeat(64))).is_err());
        assert_eq!(decimal("258").unwrap()[30..], [1, 2]);
        let max = "115792089237316195423570985008687907853269984665640564039457584007913129639935";
        assert_eq!(decimal(max).unwrap(), [0xff; 32]);
        let over = "115792089237316195423570985008687907853269984665640564039457584007913129639936";
        for bad in ["", "-1", "+1", "1.0", "1e3", " 1", "01", "0x1", "１", over] {
            assert!(decimal(bad).is_err(), "{bad}");
        }
        assert!(pad32(&[1; 33]).is_err());
        assert!(fixed::<2>("0xé1").is_err() && data("0xé").is_err());
    }

    #[test]
    fn rlp_round_trip_and_strictness() {
        for n in [0usize, 1, 55, 56, 255, 256, 70000] {
            let b = vec![0x90; n];
            let mut e = Vec::new();
            rlp_str(&mut e, &b);
            assert_eq!(rlp_item(&e).unwrap().0, Item::Str(&b));
            let l = rlp_list(&e);
            let Item::List(p) = rlp_item(&l).unwrap().0 else { panic!() };
            assert_eq!(p, e);
        }
        for bad in [&[][..], &[0x81, 5], &[0xb8, 1, 0x90], &[0x83, 1], &[0xb9, 0, 60], &[0xbf, 255, 255, 255, 255, 255, 255, 255, 255]] {
            assert!(rlp_item(bad).is_err(), "{bad:?}");
        }
    }
}
