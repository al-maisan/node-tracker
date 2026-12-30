use second::chain::Chain;
use second::claim::{Answer, Claim};
use second::codec::fixed;
use second::engine::{Engine, Printer};
use second::http::{Http, Sources};
use second::net::{Net, MAINNET};
use second::Res;
use std::collections::HashMap;
use std::io::Write;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const USAGE: &str = "usage: second check -exec URL[,URL] -beacon URL[,URL] -checkpoint 0xROOT [-network net.json] -claims FILE.jsonl";
const MAX_CLAIMS: u64 = 1 << 30;

fn read(path: &str, max: u64) -> Res<Vec<u8>> {
    let size = std::fs::metadata(path).map_err(|e| format!("{path}: {e}"))?.len();
    if size > max {
        return Err(format!("{path}: file too large"));
    }
    std::fs::read(path).map_err(|e| format!("{path}: {e}"))
}

fn unix_now() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |d| d.as_secs())
}

fn print(line: &str) {
    let mut out = std::io::stdout().lock();
    if writeln!(out, "{line}").and_then(|()| out.flush()).is_err() {
        std::process::exit(1);
    }
}

fn run() -> Res<()> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let (Some("check"), flags) = (args.first().map(String::as_str), args.get(1..).unwrap_or_default()) else {
        return Err(USAGE.into());
    };
    let mut opt: HashMap<&str, &str> = HashMap::new();
    for pair in flags.chunks(2) {
        let [name, value] = pair else { return Err(format!("{} needs a value\n{USAGE}", pair[0])) };
        let key = name.strip_prefix("--").or(name.strip_prefix('-')).unwrap_or_default();
        if !["exec", "beacon", "checkpoint", "network", "claims"].contains(&key) || opt.insert(key, value).is_some() {
            return Err(format!("unknown or repeated option {name:?}\n{USAGE}"));
        }
    }
    let get = |k: &str| opt.get(k).copied().ok_or(format!("-{k} is required\n{USAGE}"));

    let net = match opt.get("network") {
        Some(p) => String::from_utf8(read(p, 1 << 20)?).map_err(|_| "network file is not UTF-8")?,
        None => MAINNET.to_string(),
    };
    let net = Net::parse(&net)?;
    let checkpoint = fixed(get("checkpoint")?).map_err(|e| format!("-checkpoint: {e}"))?;
    let http = Arc::new(Http::new(Duration::from_secs(30)));
    let (exec, beacon) = (Sources::new(get("exec")?, http.clone())?, Sources::new(get("beacon")?, http)?);

    let file = read(get("claims")?, MAX_CLAIMS)?;
    let (mut ids, mut claims, mut invalid) = (Vec::new(), Vec::new(), Vec::new());
    for line in file.split(|b| *b == b'\n').filter(|l| !l.trim_ascii().is_empty()) {
        match Claim::parse(line) {
            Ok(c) => {
                claims.push((ids.len(), c.clone()));
                ids.push(c.id);
            }
            Err((id, why)) => {
                invalid.push((ids.len(), why));
                ids.push(id);
            }
        }
    }
    let printer = Printer::new(ids, &print);
    for (k, why) in invalid {
        printer.put(k, Answer::unknown(why));
    }
    if claims.is_empty() {
        return Ok(());
    }
    match Chain::new(&net, &exec, &beacon, &checkpoint, &unix_now) {
        Ok(chain) => {
            let (top, trouble) = chain.status();
            eprintln!("{}: finalized up to block {top}{}", net.name, trouble.map_or(String::new(), |t| format!("; {t}")));
            let engine = Engine { exec: &exec, chain: &chain, chain_id: net.chain_id, workers: 4 };
            engine.run(claims, &|k, a| printer.put(k, a));
        }
        Err(e) => claims.iter().for_each(|(k, _)| printer.put(*k, Answer::unknown(e.clone()))),
    }
    Ok(())
}

fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("{e}");
            ExitCode::from(2)
        }
    }
}
