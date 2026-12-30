//! Merkle-Patricia trie: root of an index-keyed list, and inclusion proofs.
use crate::codec::{keccak, rlp_item, rlp_items, rlp_list, rlp_str, Item};
use crate::{Res, H256};

pub(crate) fn nibbles(key: &[u8]) -> Vec<u8> {
    key.iter().flat_map(|b| [b >> 4, b & 15]).collect()
}

fn compact(path: &[u8], leaf: bool) -> Vec<u8> {
    let odd = path.len() % 2;
    let flag = (if leaf { 2 } else { 0 }) + odd as u8;
    let mut n = vec![flag];
    if odd == 0 {
        n.push(0);
    }
    n.extend_from_slice(path);
    n.as_chunks::<2>().0.iter().map(|p| p[0] << 4 | p[1]).collect()
}

fn push_ref(out: &mut Vec<u8>, node: Vec<u8>) {
    if node.len() < 32 {
        out.extend(node);
    } else {
        rlp_str(out, &keccak(&node));
    }
}

/// Encodes the node covering `items` (sorted, distinct, sharing their first `depth` nibbles).
pub(crate) fn node(items: &[(Vec<u8>, &[u8])], depth: usize) -> Vec<u8> {
    let mut p = Vec::new();
    let first = &items[0].0[depth..];
    if let [(_, value)] = items {
        rlp_str(&mut p, &compact(first, true));
        rlp_str(&mut p, value);
        return rlp_list(&p);
    }
    let last = &items[items.len() - 1].0[depth..];
    let common = first.iter().zip(last).take_while(|(a, b)| a == b).count();
    if common > 0 {
        rlp_str(&mut p, &compact(&first[..common], false));
        push_ref(&mut p, node(items, depth + common));
        return rlp_list(&p);
    }
    let (value, mut rest) = match first.is_empty() {
        true => (items[0].1, &items[1..]),
        false => (&[][..], items),
    };
    for nib in 0..16 {
        let n = rest.iter().take_while(|(k, _)| k[depth] == nib).count();
        if n == 0 {
            p.push(0x80);
        } else {
            push_ref(&mut p, node(&rest[..n], depth + 1));
            rest = &rest[n..];
        }
    }
    rlp_str(&mut p, value);
    rlp_list(&p)
}

/// Root of the trie mapping rlp(i) to values[i], as used for transactions and receipts.
pub fn list_root(values: &[Vec<u8>]) -> H256 {
    if values.is_empty() {
        return keccak(&[0x80]);
    }
    let mut items: Vec<(Vec<u8>, &[u8])> = values
        .iter()
        .enumerate()
        .map(|(i, v)| {
            let be = i.to_be_bytes();
            let mut k = Vec::new();
            rlp_str(&mut k, &be[be.iter().take_while(|b| **b == 0).count()..]);
            (nibbles(&k), v.as_slice())
        })
        .collect();
    items.sort();
    keccak(&node(&items, 0))
}

/// Walks an inclusion proof for `key` (already hashed) and returns the proven value.
pub fn prove<'a>(root: &H256, key: &H256, proof: &'a [Vec<u8>]) -> Res<&'a [u8]> {
    let path = nibbles(key);
    let mut path = path.as_slice();
    let mut proof = proof.iter();
    let mut next = |hash: &[u8]| -> Res<&'a [u8]> {
        let n = proof.next().ok_or("proof ends early")?;
        if keccak(n) != hash {
            return Err("proof node hash mismatch".into());
        }
        Ok(n)
    };
    let mut enc = next(root)?;
    loop {
        let (Item::List(payload), _, []) = rlp_item(enc)? else { return Err("proof node is not a list".into()) };
        let items = rlp_items(payload)?;
        let child = match items.len() {
            17 => {
                let (n, rest) = path.split_first().ok_or("key ends in a branch")?;
                path = rest;
                items[usize::from(*n)]
            }
            2 => {
                let Item::Str(c) = items[0].0 else { return Err("bad node path".into()) };
                let n = nibbles(c);
                let flag = *n.first().ok_or("empty node path")?;
                if flag > 3 || (flag & 1 == 0 && n[1] != 0) {
                    return Err("bad node path flag".into());
                }
                let part = &n[if flag & 1 == 1 { 1 } else { 2 }..];
                path = path.strip_prefix(part).ok_or("key is not in the trie")?;
                if flag >= 2 {
                    return match (path, items[1].0) {
                        ([], Item::Str(v)) => Ok(v),
                        _ => Err("key is not in the trie".into()),
                    };
                }
                if part.is_empty() {
                    return Err("empty extension".into());
                }
                items[1]
            }
            _ => return Err("bad proof node".into()),
        };
        enc = match child {
            (Item::Str(h), _) if h.len() == 32 => next(h)?,
            (Item::List(_), raw) if raw.len() < 32 => raw,
            _ => return Err("key is not in the trie".into()),
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::codec::to_hex;

    #[test]
    fn known_roots() {
        assert_eq!(to_hex(&list_root(&[])), "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421");
        // Single leaf, computed by hand: key 0x80, value "a".
        assert_eq!(list_root(&[b"a".to_vec()]), keccak(&[0xc4, 0x82, 0x20, 0x80, b'a']));
    }

    #[test]
    fn every_change_moves_the_root() {
        for n in [1usize, 2, 16, 17, 127, 128, 129, 300] {
            let v: Vec<Vec<u8>> = (0..n).map(|i| vec![i as u8 | 1; 1 + i % 60]).collect();
            let root = list_root(&v);
            for i in 0..n {
                let mut w = v.clone();
                w[i][0] ^= 0x40;
                assert_ne!(root, list_root(&w));
            }
            assert_ne!(root, list_root(&v[..n - 1]));
        }
    }

    #[test]
    fn proofs() {
        let (a, b) = ([0x11; 32], [0x22; 32]);
        let leaf = |k: &H256, v: &[u8]| {
            let mut p = Vec::new();
            rlp_str(&mut p, &compact(&nibbles(k)[1..], true));
            rlp_str(&mut p, v);
            rlp_list(&p)
        };
        let (la, lb) = (leaf(&a, b"one"), leaf(&b, b"two"));
        let mut p = vec![0x80];
        rlp_str(&mut p, &keccak(&la));
        rlp_str(&mut p, &keccak(&lb));
        p.extend([0x80; 14]);
        let top = rlp_list(&p);
        let root = keccak(&top);
        assert_eq!(prove(&root, &a, &[top.clone(), la.clone()]).unwrap(), b"one");
        assert_eq!(prove(&root, &b, &[top.clone(), lb.clone()]).unwrap(), b"two");
        assert!(prove(&root, &a, &[top.clone(), lb]).is_err());
        assert!(prove(&root, &[0x33; 32], &[top.clone(), la.clone()]).is_err());
        assert!(prove(&root, &a, std::slice::from_ref(&top)).is_err());
        assert!(prove(&root, &a, &[]).is_err());
        for i in 0..top.len() {
            let mut t = top.clone();
            t[i] ^= 1;
            assert!(prove(&root, &a, &[t, la.clone()]).is_err());
        }
    }
}
