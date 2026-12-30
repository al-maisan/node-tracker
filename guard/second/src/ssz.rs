//! The few SSZ hash-tree-roots the light client needs.
use crate::{Res, H256};
use sha2::{Digest, Sha256};

pub fn pair(a: &H256, b: &H256) -> H256 {
    Sha256::new().chain_update(a).chain_update(b).finalize().into()
}

/// Merkleizes chunks, padded with zero chunks to `1 << depth` leaves.
pub fn merkleize(mut nodes: Vec<H256>, depth: u32) -> H256 {
    let mut zero = [0; 32];
    if nodes.is_empty() {
        nodes.push(zero);
    }
    for _ in 0..depth {
        if nodes.len() % 2 == 1 {
            nodes.push(zero);
        }
        nodes = nodes.as_chunks::<2>().0.iter().map(|p| pair(&p[0], &p[1])).collect();
        zero = pair(&zero, &zero);
    }
    nodes[0]
}

pub fn chunks(b: &[u8]) -> Vec<H256> {
    b.chunks(32)
        .map(|c| {
            let mut out = [0; 32];
            out[..c.len()].copy_from_slice(c);
            out
        })
        .collect()
}

pub fn u64_leaf(v: u64) -> H256 {
    let mut out = [0; 32];
    out[..8].copy_from_slice(&v.to_le_bytes());
    out
}

/// Spec `is_valid_normalized_merkle_branch`: extra leading branch nodes must be zero.
pub fn check_branch(leaf: H256, branch: &[H256], gindex: u64, root: &H256) -> Res<()> {
    let depth = gindex.ilog2() as usize;
    let extra = branch.len().checked_sub(depth).ok_or("branch too short")?;
    if branch.len() > 64 || branch[..extra].iter().any(|b| *b != [0; 32]) {
        return Err("branch too long".into());
    }
    let got = branch[extra..].iter().enumerate().fold(leaf, |n, (i, b)| match gindex >> i & 1 {
        1 => pair(b, &n),
        _ => pair(&n, b),
    });
    if got == *root {
        Ok(())
    } else {
        Err("merkle branch does not match".into())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn branches() {
        let l: Vec<H256> = (0..5u8).map(|i| [i + 1; 32]).collect();
        let root = merkleize(l.clone(), 3);
        let z = [0; 32];
        // Leaf 4 (gindex 12): sibling is zero, then pair(zero, zero), then the left half.
        let left = pair(&pair(&l[0], &l[1]), &pair(&l[2], &l[3]));
        let br = vec![z, pair(&z, &z), left];
        check_branch(l[4], &br, 12, &root).unwrap();
        let padded = [vec![z, z], br.clone()].concat();
        check_branch(l[4], &padded, 12, &root).unwrap();
        assert!(check_branch(l[4], &[vec![[1; 32]], br.clone()].concat(), 12, &root).is_err());
        assert!(check_branch(l[4], &br, 13, &root).is_err());
        assert!(check_branch(l[4], &br[1..], 12, &root).is_err());
        assert!(check_branch(l[3], &br, 12, &root).is_err());
    }
}
