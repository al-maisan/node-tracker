//! Untrusted HTTP sources: time and size limits, pacing, and next-source fallback.
use crate::Res;
use serde::de::DeserializeOwned;
use serde::Deserialize;
use serde_json::value::RawValue;
use serde_json::{json, Value};
use std::io::Read;
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};

/// Largest accepted reply, after decompression.
pub const MAX_BODY: usize = 96 << 20;
const PACE: Duration = Duration::from_millis(60);
const ROUNDS: usize = 12;
const REFUSED: &str = "batch refused";
/// A failure this slow puts the source last for the penalty time.
const SLOW: Duration = Duration::from_secs(8);
const PENALTY: Duration = Duration::from_secs(300);

/// Why one attempt on one source failed.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Kind {
    /// The source asks us to slow down or is briefly unavailable.
    Busy,
    /// Transport failure or evidence that does not verify.
    Bad,
}

#[derive(Debug)]
pub struct Fail {
    pub kind: Kind,
    pub msg: String,
}

impl From<String> for Fail {
    fn from(msg: String) -> Self {
        Fail { kind: Kind::Bad, msg }
    }
}

impl From<&str> for Fail {
    fn from(msg: &str) -> Self {
        msg.to_string().into()
    }
}

pub trait Transport: Send + Sync {
    /// GET without a body, POST of JSON with one. Must bound time and size.
    fn send(&self, url: &str, body: Option<&[u8]>) -> Result<Vec<u8>, Fail>;
    fn sleep(&self, d: Duration) {
        std::thread::sleep(d);
    }
}

pub struct Http(ureq::Agent);

impl Http {
    pub fn new(timeout: Duration) -> Http {
        let config = ureq::Agent::config_builder()
            .timeout_global(Some(timeout))
            .timeout_connect(Some(Duration::from_secs(6)))
            .max_redirects(0)
            .http_status_as_error(false)
            .user_agent("eth-verifier/1.0")
            .build();
        Http(config.into())
    }
}

impl Transport for Http {
    fn send(&self, url: &str, body: Option<&[u8]>) -> Result<Vec<u8>, Fail> {
        let r = match body {
            Some(b) => self.0.post(url).header("content-type", "application/json").send(b),
            None => self.0.get(url).header("accept", "application/json").call(),
        };
        let r = r.map_err(|e| format!("request failed: {e}"))?;
        let status = r.status().as_u16();
        if status != 200 {
            let kind = if [429, 502, 503, 504].contains(&status) { Kind::Busy } else { Kind::Bad };
            return Err(Fail { kind, msg: format!("HTTP status {status}") });
        }
        let mut out = Vec::new();
        r.into_body().into_reader().take(MAX_BODY as u64 + 1).read_to_end(&mut out).map_err(|e| format!("reading reply: {e}"))?;
        if out.len() > MAX_BODY {
            return Err("reply too large".into());
        }
        Ok(out)
    }
}

#[derive(Clone)]
struct Health {
    fails: u32,
    /// Earliest next request.
    ready: Instant,
    /// Prefer other sources until then.
    rest: Instant,
    batch: usize,
    headers: bool,
}

/// A list of interchangeable, untrusted sources.
pub struct Sources {
    urls: Vec<String>,
    net: Arc<dyn Transport>,
    health: Mutex<Vec<Health>>,
}

#[derive(Deserialize)]
struct RpcErr {
    #[serde(default)]
    code: i64,
    #[serde(default)]
    message: String,
}

#[derive(Deserialize)]
struct RpcReply {
    #[serde(default)]
    id: Value,
    result: Option<Box<RawValue>>,
    error: Option<RpcErr>,
}

impl RpcReply {
    fn parse<T: DeserializeOwned>(&self) -> Result<Option<T>, Fail> {
        if let Some(e) = &self.error {
            let slow = e.code == -32005 || e.message.to_ascii_lowercase().contains("rate limit");
            let kind = if slow { Kind::Busy } else { Kind::Bad };
            let msg: String = e.message.chars().filter(|c| !c.is_control()).take(120).collect();
            return Err(Fail { kind, msg: format!("source error {}: {msg}", e.code) });
        }
        match &self.result {
            Some(r) => serde_json::from_str(r.get()).map(Some).map_err(|e| format!("bad reply: {e}").into()),
            None => Ok(None),
        }
    }
}

impl Sources {
    pub fn new(list: &str, net: Arc<dyn Transport>) -> Res<Sources> {
        let urls: Vec<String> = list.split(',').map(|u| u.trim().trim_end_matches('/').to_string()).collect();
        if urls.iter().any(|u| !(u.starts_with("https://") || u.starts_with("http://"))) {
            return Err("source URLs must start with http:// or https://".into());
        }
        let h = Health { fails: 0, ready: Instant::now(), rest: Instant::now(), batch: 100, headers: true };
        Ok(Sources { health: Mutex::new(vec![h; urls.len()]), urls, net })
    }

    pub fn len(&self) -> usize {
        self.urls.len()
    }

    pub fn is_empty(&self) -> bool {
        self.urls.is_empty()
    }

    fn health(&self) -> MutexGuard<'_, Vec<Health>> {
        self.health.lock().unwrap_or_else(|e| e.into_inner())
    }

    fn wait(&self, i: usize) -> Duration {
        self.health()[i].ready.saturating_duration_since(Instant::now())
    }

    fn send(&self, i: usize, path: &str, body: Option<&[u8]>) -> Result<Vec<u8>, Fail> {
        let wait = {
            let mut h = self.health();
            let now = Instant::now();
            let at = h[i].ready.max(now);
            h[i].ready = at + PACE;
            (at - now).min(Duration::from_secs(5))
        };
        if !wait.is_zero() {
            self.net.sleep(wait);
        }
        let start = Instant::now();
        let r = self.net.send(&format!("{}{path}", self.urls[i]), body);
        if r.is_err() && start.elapsed() > SLOW {
            self.health()[i].rest = Instant::now() + PENALTY;
        }
        r
    }

    /// Whether source `i` is set aside for now.
    pub fn resting(&self, i: usize) -> bool {
        self.wait(i) > PACE * 8 || self.health()[i].rest > Instant::now()
    }

    pub fn pause(&self, d: Duration) {
        self.net.sleep(d);
    }

    /// Runs `f` on one source after another until one attempt succeeds.
    pub fn first<T>(&self, mut f: impl FnMut(usize) -> Result<T, Fail>) -> Res<T> {
        let mut bad = vec![0; self.len()];
        let mut last = vec![String::new(); self.len()];
        for round in 0..ROUNDS {
            let mut order: Vec<(bool, usize)> =
                (0..self.len()).filter(|i| bad[*i] < 2).map(|i| (self.resting(i), i)).collect();
            order.sort();
            let Some((_, first)) = order.first() else { break };
            if round > 0 {
                self.net.sleep(self.wait(*first).clamp(Duration::from_millis(500), Duration::from_secs(20)));
            }
            for (n, (resting, i)) in order.iter().enumerate() {
                if n > 0 && *resting {
                    continue;
                }
                match f(*i) {
                    Ok(v) => {
                        self.health()[*i].fails = 0;
                        return Ok(v);
                    }
                    Err(e) => {
                        last[*i] = e.msg;
                        let mut h = self.health();
                        h[*i].fails = (h[*i].fails + 1).min(5);
                        if e.kind == Kind::Bad {
                            bad[*i] += 1;
                        }
                        // One bad answer costs nothing; repeated trouble puts the source last for a while.
                        if e.kind == Kind::Busy || h[*i].fails >= 4 {
                            let until = Instant::now() + Duration::from_secs(2 << h[*i].fails.min(4));
                            h[*i].ready = h[*i].ready.max(until);
                        }
                    }
                }
            }
        }
        let all: Vec<String> = last.iter().enumerate().map(|(i, m)| format!("source {}: {m}", i + 1)).collect();
        Err(all.join("; "))
    }

    pub fn get<T: DeserializeOwned>(&self, i: usize, path: &str) -> Result<T, Fail> {
        serde_json::from_slice(&self.send(i, path, None)?).map_err(|e| format!("bad reply: {e}").into())
    }

    /// One JSON-RPC call; `None` is a null result.
    pub fn call<T: DeserializeOwned>(&self, i: usize, method: &str, params: Value) -> Result<Option<T>, Fail> {
        let body = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).to_string();
        let raw = self.send(i, "", Some(body.as_bytes()))?;
        serde_json::from_slice::<RpcReply>(&raw).map_err(|e| format!("bad reply: {e}"))?.parse()
    }

    /// Calls `method` once per parameter set, in batches the source accepts. Results keep their order.
    pub fn batch<T: DeserializeOwned>(&self, i: usize, method: &str, params: &[Value]) -> Result<Vec<Option<T>>, Fail> {
        let mut out = Vec::with_capacity(params.len());
        while out.len() < params.len() {
            let size = self.health()[i].batch;
            let part = &params[out.len()..params.len().min(out.len() + size)];
            if let [one] = part {
                out.push(self.call(i, method, one.clone())?);
                continue;
            }
            let body: Vec<Value> = part
                .iter()
                .enumerate()
                .map(|(id, p)| json!({"jsonrpc": "2.0", "id": id, "method": method, "params": p}))
                .collect();
            let raw = self.send(i, "", Some(Value::Array(body).to_string().as_bytes()));
            let replies = raw.and_then(|r| {
                serde_json::from_slice::<Vec<RpcReply>>(&r).map_err(|_| Fail::from(REFUSED))
            });
            let replies = match replies {
                Err(e) if e.kind == Kind::Bad && size > 1 && (e.msg == REFUSED || e.msg.starts_with("HTTP")) => {
                    self.health()[i].batch = (size / 5).max(1);
                    continue;
                }
                Err(e) => {
                    // Some sources count every call in a batch against their rate limit.
                    if e.kind == Kind::Busy {
                        let mut h = self.health();
                        h[i].batch = (h[i].batch / 2).max(size.min(20));
                    }
                    return Err(e);
                }
                Ok(r) => r,
            };
            let mut slots: Vec<Option<T>> = (0..part.len()).map(|_| None).collect();
            let mut seen = vec![false; part.len()];
            for r in &replies {
                let id = r.id.as_u64().and_then(|n| usize::try_from(n).ok()).filter(|n| *n < part.len());
                let id = id.ok_or("batch reply with an unknown id")?;
                if std::mem::replace(&mut seen[id], true) {
                    return Err("batch reply with a repeated id".into());
                }
                slots[id] = r.parse()?;
            }
            if seen.contains(&false) {
                return Err("batch reply is incomplete".into());
            }
            out.extend(slots);
        }
        Ok(out)
    }

    /// Whether to ask source `i` for bare headers (cheap) rather than blocks.
    pub fn bare_headers(&self, i: usize) -> bool {
        self.health()[i].headers
    }

    pub fn no_bare_headers(&self, i: usize) {
        self.health()[i].headers = false;
    }
}
