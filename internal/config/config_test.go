package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const secret = "123456:TOP-SECRET"

// proxyEnv are the variables http.ProxyFromEnvironment reads.
var proxyEnv = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"}

// TestMain clears the proxy environment, so the developer's one can't change
// results. A child of TestOnionEnvProxy keeps the one it was given.
func TestMain(m *testing.M) {
	if os.Getenv(envChild) == "" {
		for _, k := range proxyEnv {
			os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}

// write puts the config, a token file and a cookie file in a temp dir.
func write(t *testing.T, cfg string) string {
	t.Helper()
	dir := t.TempDir()
	tok, cookie := filepath.Join(dir, "token"), filepath.Join(dir, ".cookie")
	if err := os.WriteFile(tok, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookie, []byte("__cookie__:x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(strings.NewReplacer("TOKENFILE", tok, "COOKIEFILE", cookie).Replace(cfg)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const valid = `
targets:
  - name: orendil
    node:
      kind: bitcoind
      url: http://127.0.0.1:8332
      cookie_file: COOKIEFILE
    references:
      - kind: esplora
        url: https://mempool.space/api
    alert:
      threshold: 3
    notify: [ops]
notifiers:
  - name: ops
    kind: telegram
    bot_token_file: TOKENFILE
    chat_id: "-1001234567890"
`

func TestValidDefaults(t *testing.T) {
	c, warns, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Errorf("warnings: %v", warns)
	}
	if c.Interval != 30*time.Second || c.Timeout != 10*time.Second {
		t.Errorf("durations: %s %s", c.Interval, c.Timeout)
	}
	a := c.Targets[0].Alert
	if *a.RecoverThreshold != 3 || a.For != 2 || *c.Targets[0].ReferenceOutlier != 6 {
		t.Errorf("alert defaults: %+v", a)
	}
	if c.Notifiers[0].APIURL != DefaultTelegramAPI {
		t.Errorf("api_url default = %q", c.Notifiers[0].APIURL)
	}
	if c.Notifiers[0].BotToken != secret {
		t.Error("token not resolved")
	}
	if n := c.Targets[0].References[0].Name; n != "esplora:mempool.space" {
		t.Errorf("name = %q", n)
	}
	if s := fmt.Sprintf("%v %+v %#v", c.Notifiers[0].BotToken, c.Notifiers[0], c); strings.Contains(s, "SECRET") {
		t.Errorf("secret leaks through formatting: %s", s)
	}
}

func TestInvalid(t *testing.T) {
	tests := []struct {
		name, from, to, wantErr string
	}{
		{"unknown key", "    notify: [ops]", "    notify: [ops]\n    notfy: [x]", `line 14: unknown key "notfy" in targets[0] (did you mean "notify"?)`},
		{"bad interval", "targets:", "interval: 10ms\ntargets:", "interval: must be at least 1s"},
		{"timeout > interval", "targets:", "interval: 5s\ntimeout: 6s\ntargets:", "timeout:"},
		{"bad target name", "name: orendil", "name: 'a b'", "targets[0].name"},
		{"bad node kind", "kind: bitcoind", "kind: geth", "targets[0].node.kind"},
		{"credentials in url", "http://127.0.0.1:8332", "http://u:p@127.0.0.1:8332", "must not contain credentials"},
		{"plain http to remote node", "http://127.0.0.1:8332", "http://10.0.0.5:8332", "only allowed for loopback"},
		{"plain http reference", "https://mempool.space/api", "http://mempool.space/api", "only allowed for loopback"},
		{"no auth", "      cookie_file: COOKIEFILE\n", "", "auth required"},
		{"user without password", "cookie_file: COOKIEFILE", "username: u", "password: set password_file or password_env"},
		{"recover above threshold", "threshold: 3", "threshold: 3\n      recover_threshold: 4", "must not exceed"},
		{"repeat too short", "threshold: 3", "threshold: 3\n      repeat: 30s", "targets[0].alert.repeat: must be 0 (off) or at least 1m0s"},
		{"negative repeat", "threshold: 3", "threshold: 3\n      repeat: -1h", "targets[0].alert.repeat"},
		{"repeat without unit", "threshold: 3", "threshold: 3\n      repeat: 3600", "repeat"},
		{"unknown notifier", "notify: [ops]", "notify: [nope]", `unknown notifier "nope"`},
		{"bad chat id", `"-1001234567890"`, `"x y"`, "chat_id"},
		{"token file and env", "bot_token_file: TOKENFILE", "bot_token_file: TOKENFILE\n    bot_token_env: X", "not both"},
		{"missing token env", "bot_token_file: TOKENFILE", "bot_token_env: NODE_TRACKER_TEST_UNSET", "not set"},
		{"plain http api_url", "chat_id: \"-1001234567890\"", "chat_id: \"-1001234567890\"\n    api_url: http://example.com", `api_url "http://example.com": plain http`},
		{"relative cookie path", "cookie_file: COOKIEFILE", "cookie_file: bitcoind/.cookie", `cookie_file "bitcoind/.cookie": must be an absolute path`},
		{"relative state file", "targets:", "state_file: state.json\ntargets:", `state_file "state.json": must be an absolute path`},
		{"duplicate reference", "https://mempool.space/api\n", "https://mempool.space/api\n      - kind: esplora\n        url: https://mempool.space/api\n", "duplicate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := strings.Replace(valid, tt.from, tt.to, 1)
			if cfg == valid {
				t.Fatalf("replacement %q did not apply", tt.from)
			}
			_, _, err := Load(write(t, cfg))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error leaks secret: %v", err)
			}
		})
	}
}

// Errors show the rejected value and a hint for common mistakes.
func TestErrorShowsValue(t *testing.T) {
	tests := []struct{ name, from, to, want string }{
		{"env var in url", "http://127.0.0.1:8332", "http://$ONION:8332",
			`targets[0].node.url "http://$ONION:8332": invalid character "$" in host name; YAML does not expand environment variables`},
		{"braced env var in url", "http://127.0.0.1:8332", "http://${ONION}:8332",
			`targets[0].node.url "http://${ONION}:8332": invalid character "{" in host name; YAML does not expand environment variables`},
		{"placeholder in url", "http://127.0.0.1:8332", "http://<your-node>:8332",
			`targets[0].node.url "http://<your-node>:8332": invalid character "<" in host name; this looks like a placeholder`},
		{"missing scheme", "http://127.0.0.1:8332", "127.0.0.1:8332",
			`targets[0].node.url "127.0.0.1:8332": missing scheme; add http:// or https://`},
		{"missing scheme with host", "https://mempool.space/api", "mempool.space/api",
			`targets[0].references[0].url "mempool.space/api": missing scheme; add http:// or https://`},
		{"empty url", "url: http://127.0.0.1:8332", "url: ''", `targets[0].node.url: required`},
		{"other scheme", "https://mempool.space/api", "ftp://mempool.space/api",
			`targets[0].references[0].url "ftp://mempool.space/api": must be an absolute http(s) URL`},
		{"bad port", "http://127.0.0.1:8332", "http://127.0.0.1:rpc",
			`targets[0].node.url "http://127.0.0.1:rpc": invalid port ":rpc" after host`},
		{"plain http", "http://127.0.0.1:8332", "http://10.0.0.5:8332",
			`targets[0].node.url "http://10.0.0.5:8332": plain http is only allowed for loopback and .onion hosts`},
		{"kind", "kind: bitcoind", "kind: geth", `targets[0].node.kind "geth": must be one of [bitcoind electrum]`},
		{"empty host", "http://127.0.0.1:8332", "http://:8332", `targets[0].node.url "http://:8332": missing host name, e.g. 127.0.0.1`},
		{"empty proxy host", "url: http://127.0.0.1:8332", "url: http://127.0.0.1:8332\n      proxy: socks5://:9050", `targets[0].node.proxy "socks5://:9050": missing host name`},
		{"long value clipped", "http://127.0.0.1:8332", "http://" + strings.Repeat("a", 200) + ":8332",
			`targets[0].node.url "http://` + strings.Repeat("a", maxShown-7) + `…": plain http`},
		{"chat id placeholder", `"-1001234567890"`, `"<chat id>"`,
			`notifiers[0].chat_id "<chat id>": must be a numeric chat id or @channelname; this looks like a placeholder`},
		{"env var in path", "cookie_file: COOKIEFILE", "cookie_file: $HOME/.bitcoin/.cookie",
			`targets[0].node.cookie_file "$HOME/.bitcoin/.cookie": must be an absolute path or start with ~/; YAML does not expand environment variables`},
		{"target name", "name: orendil", "name: 'a b'", `targets[0].name "a b": must match`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := strings.Replace(valid, tt.from, tt.to, 1)
			if cfg == valid {
				t.Fatalf("replacement %q did not apply", tt.from)
			}
			_, _, err := Load(write(t, cfg))
			if err == nil || !strings.Contains(err.Error(), "\n"+tt.want) {
				t.Fatalf("err = %v\nwant line %s", err, tt.want)
			}
		})
	}
}

// Notifiers have no allow_insecure, so the error must not suggest it.
func TestNotifierPlainHTTP(t *testing.T) {
	cfg := strings.Replace(valid, `chat_id: "-1001234567890"`, `chat_id: "-1001234567890"`+"\n    api_url: http://example.com", 1)
	_, _, err := Load(write(t, cfg))
	if want := "\n" + `notifiers[0].api_url "http://example.com": plain http is only allowed for loopback hosts; use https`; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("err = %v, want it to end with %s", err, want)
	}
}

// A URL password never shows up in an error, whether or not the URL parses.
func TestURLPasswordNeverShown(t *testing.T) {
	const pw = "s3cr3tPW"
	for _, tt := range []struct{ url, want string }{
		{"http://u:" + pw + "@127.0.0.1:8332", `"http://REDACTED@127.0.0.1:8332": must not contain credentials`},
		{"https://u:" + pw + "@mempool.space/api", `"https://REDACTED@mempool.space/api": must not contain credentials`},
		{"http://u:" + pw + "%zz@127.0.0.1:8332", `"http://REDACTED@127.0.0.1:8332": invalid URL; credentials`},
		{"http://u:" + pw + "/x@127.0.0.1:8332", `"http://REDACTED@127.0.0.1:8332": invalid URL; credentials`},
		{"http://u:p@" + pw + "@127.0.0.1:8332", `"http://REDACTED@127.0.0.1:8332": must not contain credentials`},
		{"http://u:" + pw + "@$HOST:8332", `"http://REDACTED@$HOST:8332": must not contain credentials`},
		{"u:" + pw + "@127.0.0.1:8332", `"REDACTED@127.0.0.1:8332": missing scheme`},
		{"http://u:" + pw + "@ftp://x@h", `"http://REDACTED@h": must not contain credentials`},
	} {
		t.Run(tt.want, func(t *testing.T) { // not tt.url: the name is part of the temp dir in the error
			_, _, err := Load(write(t, strings.Replace(valid, "http://127.0.0.1:8332", tt.url, 1)))
			if err == nil || !strings.Contains(err.Error(), "targets[0].node.url "+tt.want) {
				t.Fatalf("err = %v, want %s", err, tt.want)
			}
			if strings.Contains(err.Error(), pw) {
				t.Fatalf("error leaks the password: %v", err)
			}
		})
	}
}

// A secret pasted where its file or variable name goes is never echoed.
func TestPastedSecretNeverShown(t *testing.T) {
	const (
		token  = "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsawQ"
		pw     = "s3cr3t-Pa55word"
		cookie = "__cookie__:9f2c4a1b7e"
		node   = "      cookie_file: COOKIEFILE\n"
		auth   = "      username: u\n"
	)
	for _, tt := range []struct{ name, old, new, secret, want string }{
		{"token file", "bot_token_file: TOKENFILE", `bot_token_file: "` + token + `"`, token, "notifiers[0].bot_token_file: must be the path of a file holding the secret (absolute or ~/…), not the secret itself (value not shown); it looks like the bot token itself"},
		{"token env", "bot_token_file: TOKENFILE", `bot_token_env: "` + token + `"`, token, "notifiers[0].bot_token_env: must be the name of an environment variable, not the secret itself (value not shown)"},
		{"password file", node, auth + "      password_file: " + pw + "\n", pw, "targets[0].node.password_file: must be the path of a file holding the secret (absolute or ~/…), not the secret itself (value not shown)"},
		{"password env", node, auth + "      password_env: " + pw + "\n", pw, "targets[0].node.password_env: must be the name of an environment variable, not the secret itself (value not shown)"},
		{"password env, valid name", node, auth + "      password_env: Xk3vQ9ZbLmT2wPq8RtYs\n", "Xk3vQ9ZbLmT2wPq8RtYs", "targets[0].node.password_env: the environment variable is not set or empty (name not shown: it may be the secret itself)"},
		{"base64 password file", node, auth + "      password_file: kQ9/zX+bLmT2wPq8RtYs=\n", "kQ9/zX+bLmT2wPq8RtYs=", "targets[0].node.password_file: must be the path of a file holding the secret (absolute or ~/…), not the secret itself (value not shown)"},
		{"absolute base64 password file", node, auth + "      password_file: /kQ9zX+bLmT2wPq8RtYs=\n", "kQ9zX+bLmT2wPq8RtYs=", "targets[0].node.password_file: stat: no such file or directory (path not shown: it may be the secret itself)"},
		{"cookie file", node, "      cookie_file: " + cookie + "\n", cookie, "targets[0].node.cookie_file: must be the path of a file holding the cookie (absolute or ~/…), not the cookie itself (value not shown)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(valid, tt.old) {
				t.Fatalf("valid has no %q", tt.old)
			}
			_, _, err := Load(write(t, strings.Replace(valid, tt.old, tt.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %s", err, tt.want)
			}
			if strings.Contains(err.Error(), tt.secret) {
				t.Fatalf("error leaks the secret: %v", err)
			}
		})
	}
	// Path-shaped values, existing directories and real variable names are
	// still shown.
	missing := filepath.Join(t.TempDir(), "token")
	_, _, err := Load(write(t, strings.Replace(valid, "bot_token_file: TOKENFILE", "bot_token_file: "+missing, 1)))
	if err == nil || !strings.Contains(err.Error(), "stat "+missing+": no such file") {
		t.Fatalf("missing file in an existing dir: err = %v", err)
	}
	// Secret files are read bounded, and only if regular: /dev/zero reports
	// size 0 but never ends, and a FIFO would block.
	big := filepath.Join(t.TempDir(), "big")
	os.WriteFile(big, []byte(strings.Repeat("x", maxSecretSize+1)), 0o600)
	for path, want := range map[string]string{"/dev/zero": "not a regular file", big: "larger than 4096 bytes"} {
		_, _, err = Load(write(t, strings.Replace(valid, "bot_token_file: TOKENFILE", "bot_token_file: "+path, 1)))
		if err == nil || !strings.Contains(err.Error(), "bot_token_file: "+want) {
			t.Errorf("%s: err = %v; want %q", path, err, want)
		}
	}
	_, _, err = Load(write(t, strings.Replace(valid, "bot_token_file: TOKENFILE", "bot_token_env: NT_NO_SUCH_VAR", 1)))
	if err == nil || !strings.Contains(err.Error(), "environment variable NT_NO_SUCH_VAR is not set or empty") {
		t.Fatalf("env name: err = %v", err)
	}
	_, _, err = Load(write(t, strings.Replace(valid, "cookie_file: COOKIEFILE", "cookie_file: ./cookie", 1)))
	if err == nil || !strings.Contains(err.Error(), `cookie_file "./cookie": must be an absolute path`) {
		t.Fatalf("relative path: err = %v", err)
	}
	// A missing cookie is a warning, which hides a secret-like path too.
	_, warns, err := Load(write(t, strings.Replace(valid, "cookie_file: COOKIEFILE", "cookie_file: /kQ9zX+bLmT2wPq8RtYs=", 1)))
	if err != nil || len(warns) != 1 || !strings.Contains(warns[0], "cookie_file: (path not shown: it may be the secret itself) does not exist") || strings.Contains(warns[0], "kQ9zX") {
		t.Fatalf("missing cookie: warns = %q, err = %v", warns, err)
	}
}

// Tor Project's v3 onion address; its checksum is valid.
const onion = "2gzyxa5ihm7nsggfxnu52rck2vv4rvmdlkiu3zzui5du4xyclen53wid.onion"

func TestProxy(t *testing.T) {
	const node = "      url: http://127.0.0.1:8332\n"
	tests := []struct{ name, proxy, want string }{
		{"socks5", "socks5://127.0.0.1:9050", ""},
		{"socks5h", "socks5h://localhost:9050/", ""},
		{"http", "http://10.0.0.1:3128", ""},
		{"https", "https://proxy.example.com", ""},
		{"bad scheme", "ftp://127.0.0.1:21", `proxy "ftp://127.0.0.1:21": scheme must be one of [socks5 socks5h http https]`},
		{"no scheme", "127.0.0.1:9050", `proxy "127.0.0.1:9050": missing scheme; e.g. socks5://127.0.0.1:9050`},
		{"credentials", "socks5://u:s3cr3tPW@127.0.0.1:9050", `proxy "socks5://REDACTED@127.0.0.1:9050": must not contain credentials`},
		{"path", "http://10.0.0.1:3128/x", `proxy "http://10.0.0.1:3128/x": must be scheme://host:port`},
		{"no host", "socks5://", `proxy "socks5://": must be scheme://host:port`},
		{"env var", "socks5://$TOR:9050", `proxy "socks5://$TOR:9050": invalid character "$" in host name; YAML`},
	}
	const chat = `    chat_id: "-1001234567890"` + "\n"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// https: the plain-http rule is TestRemoteProxy's.
			c, _, err := Load(write(t, strings.Replace(valid, node, "      url: https://127.0.0.1:8332\n      proxy: "+tt.proxy+"\n", 1)))
			switch {
			case tt.want == "" && err != nil:
				t.Fatal(err)
			case tt.want == "" && (c.Targets[0].Node.Proxy != tt.proxy || c.Targets[0].Node.Timeout != 0):
				t.Fatalf("node = %+v", c.Targets[0].Node)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), "targets[0].node."+tt.want)):
				t.Fatalf("err = %v, want %s", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "s3cr3tPW"):
				t.Fatalf("error leaks the password: %v", err)
			}
		})
		t.Run("notifier "+tt.name, func(t *testing.T) {
			c, _, err := Load(write(t, strings.Replace(valid, chat, chat+"    proxy: "+tt.proxy+"\n", 1)))
			switch {
			case tt.want == "" && err != nil:
				t.Fatal(err)
			case tt.want == "" && c.Notifiers[0].Proxy != tt.proxy:
				t.Fatalf("notifier = %+v", c.Notifiers[0])
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), "notifiers[0]."+tt.want)):
				t.Fatalf("err = %v, want %s", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "s3cr3tPW"):
				t.Fatalf("error leaks the password: %v", err)
			}
			if err := CheckProxy(tt.proxy, "proxy"); (err == nil) != (tt.want == "") || err != nil && !strings.HasPrefix(err.Error(), tt.want) {
				t.Fatalf("CheckProxy = %v, want %s", err, tt.want)
			}
		})
	}
}

// A proxy on a plain-http endpoint must be loopback: it sees the traffic.
// A remote one is fine for https, or with allow_insecure.
func TestRemoteProxy(t *testing.T) {
	const node = "      url: http://127.0.0.1:8332\n"
	for proxy, want := range map[string]string{
		"http://10.0.0.1:3128":      `targets[0].node.proxy "http://10.0.0.1:3128": plain http url needs a loopback proxy`,
		"https://proxy.example.com": `targets[0].node.proxy "https://proxy.example.com": plain http url needs a loopback proxy`,
		"http://127.0.0.1:3128":     "",
	} {
		_, _, err := Load(write(t, strings.Replace(valid, node, node+"      proxy: "+proxy+"\n", 1)))
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", proxy, err)
		}
	}
	for _, n := range []string{
		"      url: https://node.example:8332\n      proxy: http://10.0.0.1:3128\n",
		node + "      proxy: http://10.0.0.1:3128\n      allow_insecure: true\n",
	} {
		if _, _, err := Load(write(t, strings.Replace(valid, node, n, 1))); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	ref := "      - kind: esplora\n        url: https://mempool.space/api\n"
	_, _, err := Load(write(t, strings.Replace(valid, ref, "      - {kind: esplora, url: \"http://localhost:3000/api\", proxy: \"socks5://10.0.0.2:1080\"}\n", 1)))
	if err == nil || !strings.Contains(err.Error(), `targets[0].references[0].proxy "socks5://10.0.0.2:1080": plain http url needs a loopback proxy`) {
		t.Errorf("reference: err = %v", err)
	}
}

func TestOnion(t *testing.T) {
	const lan = `plain http to .onion needs a loopback proxy; `
	tests := []struct {
		name, url, proxy string
		insecure         bool
		wantProxy        string
		wantErr          string
	}{
		{"defaults", "http://" + onion + ":8332", "", false, DefaultTorProxy, ""},
		{"upper case", "http://" + strings.ToUpper(onion) + ":8332", "", false, DefaultTorProxy, ""},
		{"subdomain", "https://www." + onion, "", false, DefaultTorProxy, ""},
		{"trailing dot", "http://" + onion + ".:8332", "", false, DefaultTorProxy, ""},
		{"trailing dot v2", "http://expyuzz4wqqyqhjn.onion.", "", false, "", "not a v3 onion address"},
		{"LOCALHOST proxy", "http://" + onion + ":8332", "socks5h://LOCALHOST:9050", false, "socks5h://LOCALHOST:9050", ""},
		{"own local proxy", "http://" + onion + ":8332", "socks5://127.0.0.1:9150", false, "socks5://127.0.0.1:9150", ""},
		{"localhost proxy", "http://" + onion + ":8332", "socks5h://localhost:9050", false, "socks5h://localhost:9050", ""},
		{"ipv6 loopback proxy", "http://" + onion + ":8332", "socks5://[::1]:9050", false, "socks5://[::1]:9050", ""},
		{"LAN proxy", "http://" + onion + ":8332", "socks5h://192.168.1.10:9050", false, "", lan + `"socks5h://192.168.1.10:9050" would see the RPC credentials`},
		{"http proxy", "http://" + onion + ":8332", "http://proxy.corp:3128", false, "", lan + `"http://proxy.corp:3128" would see`},
		{"LAN proxy, allow_insecure", "http://" + onion + ":8332", "socks5h://192.168.1.10:9050", true, "socks5h://192.168.1.10:9050", ""},
		{"LAN proxy, https", "https://" + onion, "socks5h://192.168.1.10:9050", false, "socks5h://192.168.1.10:9050", ""},
		{"v2", "http://expyuzz4wqqyqhjn.onion", "", false, "", "not a v3 onion address"},
		{"typo", "http://3gzyxa5ihm7nsggfxnu52rck2vv4rvmdlkiu3zzui5du4xyclen53wid.onion", "", false, "", "checksum mismatch"},
		{"not base32", "http://1gzyxa5ihm7nsggfxnu52rck2vv4rvmdlkiu3zzui5du4xyclen53wid.onion", "", false, "", "not a v3 onion address"},
		{"bad proxy", "http://" + onion, "tor://x", false, "", "scheme must be one of"},
	}
	t.Run("notifier plain http through a proxy", func(t *testing.T) { // the token must not reach a remote proxy unencrypted
		for proxy, ok := range map[string]bool{"socks5://10.0.0.2:9050": false, "http://proxy.example:3128": false, "socks5://127.0.0.1:9050": true} {
			cfg := strings.Replace(valid, `chat_id: "-1001234567890"`, `chat_id: "-1001234567890"`+"\n    api_url: http://127.0.0.1:8081\n    proxy: "+proxy, 1)
			_, _, err := Load(write(t, cfg))
			if ok != (err == nil) || !ok && !strings.Contains(err.Error(), `notifiers[0].proxy "`+proxy+`": plain http api_url needs a loopback proxy`) {
				t.Errorf("%s: err = %v", proxy, err)
			}
		}
	})
	t.Run("notifier api_url", func(t *testing.T) { // the .onion exemption is for endpoints only
		cfg := strings.Replace(valid, `chat_id: "-1001234567890"`, `chat_id: "-1001234567890"`+"\n    api_url: http://"+onion, 1)
		want := "\n" + `notifiers[0].api_url "http://` + onion + `": plain http is only allowed for loopback hosts; use https`
		if _, _, err := Load(write(t, cfg)); err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Fatalf("err = %v, want %s", err, want)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := "url: " + tt.url
			if tt.proxy != "" {
				e += "\n      proxy: " + tt.proxy
			}
			if tt.insecure {
				e += "\n      allow_insecure: true"
			}
			c, _, err := Load(write(t, strings.Replace(valid, "url: http://127.0.0.1:8332", e, 1)))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if n := c.Targets[0].Node; n.Proxy != tt.wantProxy || n.DefaultProxy != (tt.proxy == "") || n.Timeout != 30*time.Second {
				t.Fatalf("proxy = %q default = %v timeout = %s, want %q 30s", n.Proxy, n.DefaultProxy, n.Timeout, tt.wantProxy)
			}
			if r := c.Targets[0].References[0]; r.Proxy != "" || r.Timeout != 0 {
				t.Fatalf("reference got onion defaults: %+v", r)
			}
		})
	}
}

const envChild = "NT_TEST_ENV_PROXY_CONFIG"

// A .onion endpoint without proxy uses the environment's proxy, as net/http
// would, else DefaultTorProxy. net/http reads the environment once per
// process, so each case runs Load in a child process.
func TestOnionEnvProxy(t *testing.T) {
	if path := os.Getenv(envChild); path != "" {
		c, _, err := Load(path)
		if err != nil {
			fmt.Printf("RESULT error: %v\n", err)
		} else {
			fmt.Printf("RESULT proxy=%q default=%v\n", c.Targets[0].Node.Proxy, c.Targets[0].Node.DefaultProxy)
		}
		os.Exit(0)
	}
	url := "url: http://" + onion + ":8332"
	tests := []struct {
		name, env, extra, want string
	}{
		{"no env", "", "", `proxy="socks5://127.0.0.1:9050" default=true`},
		{"local Tor Browser", "HTTP_PROXY=socks5://127.0.0.1:9150", "", `proxy="" default=false`},
		{"lower case", "http_proxy=socks5://localhost:9050", "", `proxy="" default=false`},
		{"LAN", "HTTP_PROXY=socks5://192.168.1.10:9050", "",
			`targets[0].node.url "http://` + onion + `:8332": plain http to .onion needs a loopback proxy; "socks5://192.168.1.10:9050" (environment) would see`},
		{"LAN with credentials", "HTTP_PROXY=http://u:s3cr3tPW@10.0.0.1:3128", "", `"http://REDACTED@10.0.0.1:3128" (environment) would see`},
		{"LAN, allow_insecure", "HTTP_PROXY=socks5://192.168.1.10:9050", "\n      allow_insecure: true", `proxy="" default=false`},
		{"NO_PROXY", "HTTP_PROXY=socks5://192.168.1.10:9050 NO_PROXY=.onion", "", `proxy="socks5://127.0.0.1:9050" default=true`},
		{"HTTPS_PROXY ignored for http", "HTTPS_PROXY=socks5://192.168.1.10:9050", "", `proxy="socks5://127.0.0.1:9050" default=true`},
		{"explicit proxy wins", "HTTP_PROXY=socks5://192.168.1.10:9050", "\n      proxy: socks5://127.0.0.1:9150", `proxy="socks5://127.0.0.1:9150" default=false`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := write(t, strings.Replace(valid, "url: http://127.0.0.1:8332", url+tt.extra, 1))
			cmd := exec.Command(os.Args[0], "-test.run=^TestOnionEnvProxy$")
			cmd.Env = os.Environ()
			for _, k := range proxyEnv {
				cmd.Env = append(cmd.Env, k+"=")
			}
			cmd.Env = append(append(cmd.Env, envChild+"="+path), strings.Fields(tt.env)...)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "RESULT ") || !strings.Contains(string(out), tt.want) {
				t.Fatalf("got %s(%v), want %s", out, err, tt.want)
			}
			if strings.Contains(string(out), "s3cr3tPW") {
				t.Fatalf("leaks the proxy password: %s", out)
			}
		})
	}
}

// .onion: per-call timeout is max(timeout, 30s), at most interval.
func TestOnionTimeout(t *testing.T) {
	for _, tt := range []struct {
		top  string
		want time.Duration
	}{
		{"", 30 * time.Second},
		{"timeout: 45s\ninterval: 1m\n", 45 * time.Second},
		{"interval: 20s\n", 20 * time.Second},
		{"interval: 2m\n", 30 * time.Second},
	} {
		cfg := tt.top + strings.Replace(valid, "url: http://127.0.0.1:8332", "url: http://"+onion+":8332", 1)
		c, _, err := Load(write(t, cfg))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Targets[0].Node.Timeout; got != tt.want {
			t.Errorf("%q: timeout = %s, want %s", tt.top, got, tt.want)
		}
	}
}

func TestAllErrorsReported(t *testing.T) {
	cfg := strings.NewReplacer("threshold: 3", "threshold: 3\n      recover_threshold: 4", `"-1001234567890"`, `"x y"`).Replace(valid)
	_, _, err := Load(write(t, cfg))
	if err == nil || !strings.Contains(err.Error(), "recover_threshold") || !strings.Contains(err.Error(), "chat_id") {
		t.Fatalf("err = %v", err)
	}
}

func TestWarnings(t *testing.T) {
	path := write(t, strings.Replace(valid, "    references:\n      - kind: esplora\n        url: https://mempool.space/api\n", "    references: []\n", 1))
	os.Chmod(filepath.Join(filepath.Dir(path), "token"), 0o644)
	_, warns, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 2 || !strings.Contains(warns[0]+warns[1], "no references") || !strings.Contains(warns[0]+warns[1], "chmod o-rwx") {
		t.Fatalf("warns = %q", warns)
	}
}

// An Esplora on the node's host (same host, or both loopback) may follow the
// node, so it is marked and, if it is the only kind, warned about.
func TestNodeHostReferences(t *testing.T) {
	refs := `    references:
      - {kind: esplora, url: "http://localhost:3000/api"}
      - {kind: esplora, url: "http://127.0.0.1:3002/api"}
      - {kind: bitcoind, url: "http://127.0.0.1:18332", cookie_file: COOKIEFILE}
      - {kind: esplora, url: "https://mempool.space/api"}
`
	c, warns, err := Load(write(t, strings.Replace(valid, "    references:\n      - kind: esplora\n        url: https://mempool.space/api\n", refs, 1)))
	if err != nil || len(warns) != 0 {
		t.Fatalf("err = %v, warns = %q", err, warns)
	}
	var got []bool
	for _, r := range c.Targets[0].References {
		got = append(got, r.NodeHost)
	}
	if fmt.Sprint(got) != "[true true false false]" {
		t.Fatalf("NodeHost = %v", got)
	}
	only := "    references:\n      - {kind: esplora, url: \"http://localhost:3000/api\"}\n"
	_, warns, err = Load(write(t, strings.Replace(valid, "    references:\n      - kind: esplora\n        url: https://mempool.space/api\n", only, 1)))
	if err != nil || len(warns) != 1 || !strings.Contains(warns[0], "every reference is an Esplora server on the node's host") {
		t.Fatalf("err = %v, warns = %q", err, warns)
	}
}

func TestSameHost(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"http://127.0.0.1:8332", "http://localhost:3000", true},
		{"http://LOCALHOST:8332", "http://[::1]:3000", true},
		{"http://[::1]:8332", "http://127.0.0.2:3000", true},
		{"http://Node.lan:8332", "http://node.LAN:3000/api", true},
		{"http://127.0.0.1:8332", "https://mempool.space/api", false},
		{"http://10.0.0.5:8332", "http://10.0.0.6:3000", false},
		{"http://" + onion + ":8332", "http://" + onion + ":3000", true},
		{"%zz", "%zz", false},
	} {
		if got := sameHost(tt.a, tt.b); got != tt.want {
			t.Errorf("sameHost(%q, %q) = %v", tt.a, tt.b, got)
		}
	}
}

// localhost is loopback in any case, as in torctl.
func TestLoopbackCase(t *testing.T) {
	for _, h := range []string{"localhost", "LOCALHOST", "LocalHost", "127.0.0.2", "::1"} {
		if !IsLoopback(h) {
			t.Errorf("IsLoopback(%q) = false", h)
		}
	}
	for _, h := range []string{"", "localhost.lan", "10.0.0.1"} {
		if IsLoopback(h) {
			t.Errorf("IsLoopback(%q) = true", h)
		}
	}
	if _, _, err := Load(write(t, strings.Replace(valid, "http://127.0.0.1:8332", "http://LOCALHOST:8332", 1))); err != nil {
		t.Fatal(err)
	}
}

// A missing cookie is a warning: bitcoind writes it on start.
func TestMissingCookie(t *testing.T) {
	missing := filepath.Join(t.TempDir(), ".cookie")
	c, warns, err := Load(write(t, strings.Replace(valid, "COOKIEFILE", missing, 1)))
	if err != nil {
		t.Fatal(err)
	}
	want := "targets[0].node.cookie_file: " + missing + " does not exist; bitcoind is not started yet or its datadir is elsewhere. For a remote node, use username and password_file"
	if len(warns) != 1 || warns[0] != want || c.Targets[0].Node.CookieFile != missing {
		t.Fatalf("warns = %q", warns)
	}
}

func TestEnvSecretAndPassword(t *testing.T) {
	t.Setenv("NT_TOKEN", secret)
	t.Setenv("NT_PW", "pw")
	cfg := strings.NewReplacer(
		"bot_token_file: TOKENFILE", "bot_token_env: NT_TOKEN",
		"cookie_file: COOKIEFILE", "username: u\n      password_env: NT_PW",
	).Replace(valid)
	c, _, err := Load(write(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	if c.Notifiers[0].BotToken != secret || c.Targets[0].Node.Password != "pw" {
		t.Fatal("secrets not resolved from env")
	}
}

func TestEmptyAndMissing(t *testing.T) {
	if _, _, err := Load(write(t, "")); err == nil {
		t.Error("empty: want error")
	}
	for _, extra := range []string{"---\n" + valid, "---\nfoo: [\n", "---\n"} {
		if _, _, err := Load(write(t, valid+extra)); err == nil || !strings.Contains(err.Error(), "more than one YAML document") {
			t.Errorf("two documents: err = %v", err)
		}
	}
	if _, _, err := Load(write(t, "---\n"+valid)); err != nil {
		t.Errorf("leading ---: %v", err)
	}
	path := filepath.Join(t.TempDir(), "nope.yaml")
	_, _, err := Load(path)
	if want := "no config at " + path + "; " + NoConfigHint; err == nil || err.Error() != want || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: err = %v, want %s wrapping fs.ErrNotExist", err, want)
	}
}

// YAML type errors are in the config's terms: path, value, what is
// expected, and no Go type names.
func TestYAMLErrors(t *testing.T) {
	tests := []struct{ name, from, to, want string }{
		{"typo", "      threshold: 3", "      treshold: 3", `line 12: unknown key "treshold" in targets[0].alert (did you mean "threshold"?)`},
		{"case", "      threshold: 3", "      Threshold: 3", `line 12: unknown key "Threshold" in targets[0].alert (did you mean "threshold"?)`},
		{"no suggestion", "    notify: [ops]", "    notify: [ops]\n    colour: red", `line 14: unknown key "colour" in targets[0]` + "\n"},
		{"top level", "targets:", "intervall: 30s\ntargets:", `line 2: unknown key "intervall" at the top level (did you mean "interval"?)`},
		{"node", "      kind: bitcoind", "      kind: bitcoind\n      cookie: x", `line 6: unknown key "cookie" in targets[0].node` + "\n"},
		{"flow mapping", "    alert:\n      threshold: 3", "    alert: {threshold: 3, fro: 2}", `line 11: unknown key "fro" in targets[0].alert` + "\n"},
		{"flow mapping value", "    alert:\n      threshold: 3", "    alert: {threshold: x}", `line 11: targets[0].alert.threshold "x": must be a whole number, 0 or more`},
		{"notifier", "    chat_id:", "    chatid:", `line 18: unknown key "chatid" in notifiers[0] (did you mean "chat_id"?)`},
		{"duration", "targets:", "interval: soon\ntargets:", `line 2: interval "soon": must be a duration such as 30s or 5m`},
		{"negative", "threshold: 3", "threshold: -1", `line 12: targets[0].alert.threshold "-1": must be a whole number, 0 or more`},
		{"long value", "threshold: 3", "threshold: three-blocks", `line 12: targets[0].alert.threshold "three-blocks": must be a whole number, 0 or more`},
		{"bool", "      kind: bitcoind", "      kind: bitcoind\n      allow_insecure: maybe", `line 6: targets[0].node.allow_insecure "maybe": must be true or false`},
		{"list", "notify: [ops]", "notify: {ops: x}", `line 13: targets[0].notify: must be a list`},
		{"list item", "notify: [ops]", "notify: [[ops]]", `line 13: targets[0].notify[0]: must be a single value, not a list or mapping`},
		{"mapping", "    alert:\n      threshold: 3", "    alert: 3", `line 11: targets[0].alert "3": must be a mapping of keys and values`},
		{"long key clipped", "      threshold: 3", "      " + strings.Repeat("k", 200) + ": 3", `line 12: unknown key "` + strings.Repeat("k", maxShown) + `…" in targets[0].alert` + "\n"},
		{"long value clipped", "threshold: 3", "threshold: " + strings.Repeat("v", 200), `line 12: targets[0].alert.threshold "` + strings.Repeat("v", maxShown) + `…": must be a whole number, 0 or more`},
		{"reference", "      - kind: esplora\n        url: https://mempool.space/api", "      - https://mempool.space/api", `line 9: targets[0].references[0] "https://mempool.space/api": must be a mapping of keys and values`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := strings.Replace(valid, tt.from, tt.to, 1)
			if cfg == valid {
				t.Fatalf("replacement %q did not apply", tt.from)
			}
			_, _, err := Load(write(t, cfg))
			if err == nil || !strings.Contains(err.Error()+"\n", ": invalid config:\n"+tt.want) {
				t.Fatalf("err = %v\nwant %s", err, tt.want)
			}
			if _, msg, _ := strings.Cut(err.Error(), "invalid config:"); strings.Contains(msg, "config.") || strings.Contains(msg, "uint64") || strings.Contains(msg, "time.") {
				t.Fatalf("Go type name in %v", err)
			}
		})
	}
	t.Run("all reported", func(t *testing.T) {
		_, _, err := Load(write(t, strings.NewReplacer("threshold: 3", "treshold: 3", "targets:", "interval: x\ntargets:").Replace(valid)))
		if err == nil || !strings.Contains(err.Error(), `interval "x"`) || !strings.Contains(err.Error(), `"treshold"`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("syntax", func(t *testing.T) {
		if _, _, err := Load(write(t, "targets: [\n")); err == nil || !strings.Contains(err.Error(), "did not find expected node content") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestDistance(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		d    int
	}{{"", "", 0}, {"", "abc", 3}, {"treshold", "threshold", 1}, {"kitten", "sitting", 3}, {"für", "fur", 1}} {
		if d := distance(tt.a, tt.b); d != tt.d {
			t.Errorf("distance(%q, %q) = %d, want %d", tt.a, tt.b, d, tt.d)
		}
	}
}

func TestDefaultStatePath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if p, _ := DefaultStatePath(); p != "/xdg/state/node-tracker/state.json" {
		t.Errorf("p = %s", p)
	}
	t.Setenv("XDG_STATE_HOME", "relative") // spec: ignore non-absolute
	t.Setenv("HOME", "/home/u")
	if p, _ := DefaultStatePath(); p != "/home/u/.local/state/node-tracker/state.json" {
		t.Errorf("p = %s", p)
	}
}

// The config path is the same on every OS, macOS included.
func TestDefaultConfigPath(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	for _, tt := range []struct{ xdg, want string }{
		{"/xdg/config", "/xdg/config/node-tracker/config.yaml"},
		{"relative", "/home/u/.config/node-tracker/config.yaml"}, // spec: ignore non-absolute
		{"", "/home/u/.config/node-tracker/config.yaml"},
	} {
		t.Setenv("XDG_CONFIG_HOME", tt.xdg)
		if p, err := DefaultConfigPath(); err != nil || p != tt.want {
			t.Errorf("XDG_CONFIG_HOME=%q: %s %v, want %s", tt.xdg, p, err, tt.want)
		}
	}
}

// The shipped example must stay valid.
func TestExampleConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tok := filepath.Join(home, ".config", "node-tracker", "telegram-token")
	os.MkdirAll(filepath.Dir(tok), 0o700)
	os.WriteFile(tok, []byte(secret), 0o600)
	c, warns, err := Load("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range warns { // the example's cookie may not exist here
		if !strings.HasPrefix(w, "targets[0].node.cookie_file: ") {
			t.Errorf("warning: %s", w)
		}
	}
	if c.Notifiers[0].BotToken != secret {
		t.Fatal("token not resolved")
	}
}

// CheckEndpoint validates and defaults one endpoint as Load does, with the
// password as given.
func TestCheckEndpoint(t *testing.T) {
	e, _, err := CheckEndpoint(Endpoint{Kind: KindBitcoind, URL: "http://" + onion + ":8332", Username: "u", Password: "pw"}, "node", NodeKinds)
	if err != nil || e.Proxy != DefaultTorProxy || !e.DefaultProxy || e.Timeout != onionTimeout || e.Name != "bitcoind:"+onion+":8332" || e.Password != "pw" {
		t.Fatalf("onion: %+v, %v", e, err)
	}
	for _, tc := range []struct {
		e    Endpoint
		want string
	}{
		{Endpoint{Kind: KindBitcoind, URL: "http://10.0.0.2:8332", Username: "u", Password: "pw"}, `node.url "http://10.0.0.2:8332": plain http is only allowed`},
		{Endpoint{Kind: KindBitcoind, URL: "http://127.0.0.1:8332", Username: "u"}, "node.password: required"},
		{Endpoint{Kind: KindBitcoind, URL: "127.0.0.1:8332", CookieFile: "/c"}, "missing scheme"},
		{Endpoint{Kind: KindEsplora, URL: "https://x", Username: "u"}, "esplora takes no auth fields"},
	} {
		if _, _, err := CheckEndpoint(tc.e, "node", ReferenceKinds); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err = %v, want %q", tc.e, err, tc.want)
		}
	}

	// electrum: nodes only, tcp://host:port, no auth, SOCKS proxies only;
	// plain tcp beyond loopback and .onion needs allow_insecure.
	e, _, err = CheckEndpoint(Endpoint{Kind: KindElectrum, URL: "tcp://" + onion + ":50001"}, "node", NodeKinds)
	if err != nil || e.Proxy != DefaultTorProxy || !e.DefaultProxy || e.Timeout != onionTimeout || e.Name != "electrum:"+onion+":50001" {
		t.Fatalf("electrum onion: %+v, %v", e, err)
	}
	t.Setenv("HTTP_PROXY", "http://10.0.0.9:3128") // ignored: not an http URL
	if e, _, err := CheckEndpoint(Endpoint{Kind: KindElectrum, URL: "tcp://" + onion + ":50001"}, "node", NodeKinds); err != nil || !e.DefaultProxy {
		t.Errorf("electrum onion with HTTP_PROXY: %+v, %v", e, err)
	}
	for _, e := range []Endpoint{
		{Kind: KindElectrum, URL: "tcp://127.0.0.1:50001"},
		{Kind: KindElectrum, URL: "tcp://10.0.0.2:50001", AllowInsecure: true},
		{Kind: KindElectrum, URL: "tcp://" + onion + ":50001", Proxy: "socks5h://127.0.0.1:9150"},
	} {
		if _, _, err := CheckEndpoint(e, "node", NodeKinds); err != nil {
			t.Errorf("%+v: %v", e, err)
		}
	}
	for _, tc := range []struct {
		e     Endpoint
		kinds []string
		want  string
	}{
		{Endpoint{Kind: KindElectrum, URL: "tcp://10.0.0.2:50001"}, NodeKinds, `node.url "tcp://10.0.0.2:50001": plain tcp is only allowed for loopback and .onion hosts; set allow_insecure`},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1"}, NodeKinds, "must be tcp://host:port"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1:50001/x"}, NodeKinds, "must be tcp://host:port"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1:99999"}, NodeKinds, "port must be 1-65535"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1:0"}, NodeKinds, "port must be 1-65535"},
		{Endpoint{Kind: KindElectrum, URL: "ssl://127.0.0.1:50002"}, NodeKinds, "must be tcp://host:port"},
		{Endpoint{Kind: KindElectrum, URL: "127.0.0.1:50001"}, NodeKinds, "missing scheme; add tcp://"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://u:secret@127.0.0.1:50001"}, NodeKinds, "must not contain credentials"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1:50001", Username: "u"}, NodeKinds, "electrum takes no auth fields"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://" + onion + ":50001", Proxy: "http://127.0.0.1:8118"}, NodeKinds, "electrum needs a SOCKS proxy"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://" + onion + ":50001", Proxy: "socks5://10.0.0.9:9050"}, NodeKinds, "plain tcp to .onion needs a loopback proxy"},
		{Endpoint{Kind: KindElectrum, URL: "tcp://127.0.0.1:50001"}, ReferenceKinds, "must be one of"},
	} {
		_, _, err := CheckEndpoint(tc.e, "node", tc.kinds)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err = %v, want %q", tc.e, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%+v: err shows the password: %v", tc.e, err)
		}
	}
	if CheckName("my-node") != nil || CheckName("a b") == nil || CheckChatID("-100123") != nil || CheckChatID("@ab") == nil ||
		CheckBotToken("1:abc") != nil || CheckBotToken("1:a/b") == nil {
		t.Error("CheckName / CheckChatID / CheckBotToken")
	}
}

// A marshalled Config loads back as it was: empty fields are left out, an
// empty references list stays.
func TestMarshalRoundTrip(t *testing.T) {
	zero, three := uint64(0), uint64(3)
	in := Config{
		Targets: []Target{{Name: "n", Node: Endpoint{Kind: KindBitcoind, URL: "http://127.0.0.1:8332", CookieFile: "COOKIEFILE"},
			References: []Endpoint{}, Alert: Alert{Threshold: &three, RecoverThreshold: &zero, For: 2}}},
		Notifiers: []Notifier{{Name: "tg", Kind: KindTelegram, BotTokenFile: "TOKENFILE", ChatID: "42"}},
	}
	b, err := yaml.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "username") || strings.Contains(s, "interval") || !strings.Contains(s, "references: []") || !strings.Contains(s, "recover_threshold: 0") {
		t.Fatalf("marshalled:\n%s", s)
	}
	c, _, err := Load(write(t, string(b)))
	if err != nil || len(c.Targets[0].References) != 0 || *c.Targets[0].Alert.RecoverThreshold != 0 || c.Targets[0].Notify[0] != "tg" {
		t.Fatalf("load: %+v, %v", c, err)
	}
}

// HideCookie tells the bitcoind source to keep a secret-like cookie_file
// out of its runtime errors, as Load keeps it out of its warning.
func TestHideCookie(t *testing.T) {
	for _, tt := range []struct {
		cookie string
		want   bool
	}{{"COOKIEFILE", false}, {"/kQ9zX+bLmT2wPq8RtYs=", true}} {
		c, _, err := Load(write(t, strings.Replace(valid, "cookie_file: COOKIEFILE", "cookie_file: "+tt.cookie, 1)))
		if err != nil || c.Targets[0].Node.HideCookie != tt.want {
			t.Fatalf("%s: err = %v, HideCookie = %v", tt.cookie, err, c != nil && c.Targets[0].Node.HideCookie)
		}
	}
}

// name is optional and follows the target name rules; it goes into every
// message.
func TestTrackerName(t *testing.T) {
	c, _, err := Load(write(t, "name: shb\n"+valid))
	if err != nil || c.Name != "shb" {
		t.Fatalf("name: %v, %q", err, c.Name)
	}
	if _, _, err := Load(write(t, "name: \"my tracker\"\n"+valid)); err == nil || !strings.Contains(err.Error(), `name "my tracker": must match`) {
		t.Fatalf("bad name: %v", err)
	}
}

func TestTorControl(t *testing.T) {
	onionNode := "url: http://" + onion + ":8332"
	tests := []struct {
		name, node, ctl, wantErr string
	}{
		{"unix socket", onionNode, "unix:/run/tor/control", ""},
		{"loopback port", onionNode, "127.0.0.1:9051", ""},
		{"not .onion", "url: http://127.0.0.1:8332", "unix:/run/tor/control", `targets[0].node.tor_control "unix:/run/tor/control": only for a .onion url`},
		{"remote port", onionNode, "10.0.0.5:9051", `targets[0].node.tor_control "10.0.0.5:9051": host must be loopback`},
		{"relative socket", onionNode, "unix:run/tor/control", "needs an absolute path"},
		{"no port", onionNode, "127.0.0.1", "must be unix:/path or host:port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, err := Load(write(t, strings.Replace(valid, "url: http://127.0.0.1:8332", tt.node+"\n      tor_control: "+tt.ctl, 1)))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Targets[0].Node.TorControl; got != tt.ctl {
				t.Fatalf("tor_control = %q", got)
			}
		})
	}
	t.Run("reference", func(t *testing.T) {
		cfg := strings.Replace(valid, "url: https://mempool.space/api", "url: https://mempool.space/api\n        tor_control: unix:/run/tor/control", 1)
		if _, _, err := Load(write(t, cfg)); err == nil || !strings.Contains(err.Error(), "references[0].tor_control: only the node may have one") {
			t.Fatalf("err = %v", err)
		}
	})
}
