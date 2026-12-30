//! Independent verifier of Ethereum payment claims. The only trusted input is a beacon checkpoint root.
#![forbid(unsafe_code)]

pub mod block;
pub mod chain;
pub mod claim;
pub mod codec;
pub mod engine;
pub mod http;
pub mod light;
pub mod net;
pub mod ssz;
pub mod trie;

#[cfg(test)]
mod sim;

pub type H256 = [u8; 32];
pub type Addr = [u8; 20];
pub type Res<T> = Result<T, String>;
