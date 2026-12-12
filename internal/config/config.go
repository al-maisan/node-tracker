// Package config loads and validates the YAML configuration and resolves
// secrets from files or environment variables.
package config

import (
	"bytes"
	"crypto/sha3"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/al-maisan/node-tracker/internal/fsx"
	"github.com/al-maisan/node-tracker/internal/torctl"
)

// Kinds known to the validator. Adding a kind means: list it here, validate
// its fields below and give it a constructor in package app.
const (
	KindBitcoind = "bitcoind"
	KindElectrum = "electrum"
	KindEsplora  = "esplora"
	KindTelegram = "telegram"

	DefaultTelegramAPI = "https://api.telegram.org"
	DefaultTorProxy    = "socks5://127.0.0.1:9050" // proxy of .onion endpoints without one
	DefaultTorControl  = "unix:/run/tor/control"   // Tor's control socket on Debian/Ubuntu; setup offers it
	DefaultTimeout     = 10 * time.Second          // per call, if the config sets no timeout
	MaxFor             = 100                       // most ticks alert.for and alert.down_for may ask for
	MinRepeat          = time.Minute               // shortest alert.repeat
)

var (
	NodeKinds      = []string{KindBitcoind, KindElectrum}
	ReferenceKinds = []string{KindBitcoind, KindEsplora}
	NotifierKinds  = []string{KindTelegram}
	proxySchemes   = []string{"socks5", "socks5h", "http", "https"}
)

const (
	defaultInterval  = 30 * time.Second
	onionTimeout     = 30 * time.Second // minimum per-call timeout for .onion hosts
	defaultThreshold = 3
	defaultRecover   = 1
	defaultFor       = 2
	defaultOutlier   = 6
	maxConfigSize    = 1 << 20
	maxSecretSize    = 4 << 10
)

var (
	nameRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	chatIDRE = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{5,32})$`)
	schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	envRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// Only conventional names are echoed: many generated passwords are also
	// valid (mixed-case) variable names.
	envShownRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
	tokenRE    = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{30,}$`)
)

// Secret is a resolved secret. It formats as "REDACTED" so it can't leak
// through logs or %v.
type Secret string

func (Secret) String() string   { return "REDACTED" }
func (Secret) GoString() string { return `"REDACTED"` }

// Config is the validated configuration. Empty fields are left out when it
// is marshalled, as setup does, except targets, node and references: an empty
// list of references means none.
type Config struct {
	Name      string        `yaml:"name,omitempty"` // of this tracker, shown in every message; "" for none
	Interval  time.Duration `yaml:"interval,omitempty"`
	Timeout   time.Duration `yaml:"timeout,omitempty"`
	StateFile string        `yaml:"state_file,omitempty"`
	Targets   []Target      `yaml:"targets"`
	Notifiers []Notifier    `yaml:"notifiers,omitempty"`

	Detected *Detected `yaml:"-"` // the local bitcoind, if a target's node was left out
}

// Target is one watched node.
type Target struct {
	Name             string     `yaml:"name"`
	Node             Endpoint   `yaml:"node"`
	References       []Endpoint `yaml:"references"`
	ReferenceOutlier *uint64    `yaml:"reference_outlier,omitempty"` // default 6; 0 disables
	Alert            Alert      `yaml:"alert,omitempty"`
	Notify           []string   `yaml:"notify,omitempty"`

	DefaultRefs bool `yaml:"-"` // derived: references left out, so the public ones of the chain
}

// Endpoint is a node or a reference.
type Endpoint struct {
	Kind          string `yaml:"kind"`
	URL           string `yaml:"url"`
	CookieFile    string `yaml:"cookie_file,omitempty"`
	Username      string `yaml:"username,omitempty"`
	PasswordFile  string `yaml:"password_file,omitempty"`
	PasswordEnv   string `yaml:"password_env,omitempty"`
	AllowInsecure bool   `yaml:"allow_insecure,omitempty"`
	Proxy         string `yaml:"proxy,omitempty"`       // empty: from the environment; for .onion, DefaultTorProxy if the environment has none
	TorControl    string `yaml:"tor_control,omitempty"` // nodes on .onion: control port of the local Tor, sent NEWNYM while the node is down

	Name         string         `yaml:"-"` // derived: kind:host
	Password     Secret         `yaml:"-"` // resolved from PasswordFile / PasswordEnv
	Timeout      time.Duration  `yaml:"-"` // derived: per-call timeout of .onion hosts; 0 means Config.Timeout
	DefaultProxy bool           `yaml:"-"` // derived: Proxy was set to DefaultTorProxy
	NodeHost     bool           `yaml:"-"` // derived, references: an Esplora server on the node's host, likely fed by the node
	HideCookie   bool           `yaml:"-"` // derived: CookieFile may be a pasted secret, so keep it out of messages (see ShownPath)
	CookieOwner  *fsx.FileOwner `yaml:"-"` // setup as root: the identity of another user's cookie at listing time; setup reads the cookie only while it keeps it
}

// Alert holds the thresholds. Pointers tell "unset" from 0.
type Alert struct {
	Threshold        *uint64       `yaml:"threshold,omitempty"`
	RecoverThreshold *uint64       `yaml:"recover_threshold,omitempty"`
	For              int           `yaml:"for,omitempty"`
	DownFor          int           `yaml:"down_for,omitempty"` // default: For
	Repeat           time.Duration `yaml:"repeat,omitempty"`   // default: 0 (off)
}

// Notifier is an alert channel.
type Notifier struct {
	Name         string `yaml:"name"`
	Kind         string `yaml:"kind"`
	BotTokenFile string `yaml:"bot_token_file,omitempty"`
	BotTokenEnv  string `yaml:"bot_token_env,omitempty"`
	ChatID       string `yaml:"chat_id"`
	APIURL       string `yaml:"api_url,omitempty"` // optional, for a self-hosted Bot API server
	Proxy        string `yaml:"proxy,omitempty"`   // empty: from the environment

	BotToken Secret `yaml:"-"`
}

// Load is LoadEnv on the real machine.
func Load(path string) (*Config, []string, error) { return LoadEnv(path, SystemEnv()) }

// LoadEnv reads, defaults and validates the file at path and resolves
// secrets. A target without node gets the local bitcoind, detected in env.
// Every problem is reported in one joined error. Warnings are non-fatal
// findings, such as a secret file readable by others.
func LoadEnv(path string, env Env) (*Config, []string, error) {
	raw, err := Read(path)
	if err != nil {
		return nil, nil, err
	}
	return Parse(path, raw, env)
}

// Read reads the config file at path, which must be at most 1 MiB. A
// missing file is a NoConfigError.
func Read(path string) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, NoConfigError{path, err}
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxConfigSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxConfigSize)
	}
	return raw, nil
}

// Parse is LoadEnv for raw, the contents of the config file at path.
func Parse(path string, raw []byte, env Env) (*Config, []string, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, fmt.Errorf("%s: empty config", path)
		}
		return nil, nil, fmt.Errorf("%s: invalid config:\n%w", path, yamlError(raw, err))
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("%s: invalid config: more than one YAML document (a '---' line); a config is a single document", path)
	}
	v := &validator{}
	c.validate(v, env)
	if err := errors.Join(v.errs...); err != nil {
		return nil, v.warns, fmt.Errorf("%s: invalid config:\n%w", path, err)
	}
	return &c, v.warns, nil
}

// NoConfigHint tells how to create a config. It follows "no config at
// <path>; ".
const NoConfigHint = "run 'node-tracker setup' to create one, or copy examples/config.yaml there and edit it; see docs/configuration.md"

// NoConfigError is Load's error for a missing file. It unwraps to
// fs.ErrNotExist.
type NoConfigError struct {
	Path string
	Err  error
}

func (e NoConfigError) Error() string {
	return fmt.Sprintf("no config at %s; %s", e.Path, NoConfigHint)
}
func (e NoConfigError) Unwrap() error { return e.Err }

type validator struct {
	errs  []error
	warns []string
	given bool // secrets are given in the struct, not read from *_file / *_env
}

func (v *validator) errf(path, format string, a ...any) {
	v.errs = append(v.errs, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, a...)))
}

// bad is errf for a field whose value is shown, with a hint for common
// mistakes. value must not be a secret; URLs go through redactURL first.
func (v *validator) bad(path, value, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	switch {
	case strings.Contains(value, "$"):
		msg += "; YAML does not expand environment variables"
	case strings.Contains(value, "<") && strings.Contains(value, ">"):
		msg += "; this looks like a placeholder"
	}
	v.errf(fmt.Sprintf("%s %q", path, clip(value)), "%s", msg)
}

// maxShown is the most runes of a value an error shows.
const maxShown = 120

// clip cuts s to maxShown runes, marking the cut with "…", so that a long
// value does not make a very long error line.
func clip(s string) string {
	if r := []rune(s); len(r) > maxShown {
		return string(r[:maxShown]) + "…"
	}
	return s
}

func (c *Config) validate(v *validator, env Env) {
	if c.Name != "" {
		if err := CheckName(c.Name); err != nil {
			v.bad("name", c.Name, "%v", err)
		}
	}
	c.StateFile = ExpandHome(c.StateFile)
	if c.StateFile != "" && !filepath.IsAbs(c.StateFile) {
		v.bad("state_file", c.StateFile, "must be an absolute path or start with ~/")
	}
	if c.Interval == 0 {
		c.Interval = defaultInterval
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.Interval < time.Second {
		v.errf("interval", "must be at least 1s")
	}
	if c.Timeout < 0 || c.Timeout > c.Interval {
		v.errf("timeout", "must be positive and at most interval (%s)", c.Interval)
	}

	notifiers := map[string]bool{}
	for i := range c.Notifiers {
		n := &c.Notifiers[i]
		p := fmt.Sprintf("notifiers[%d]", i)
		if err := CheckName(n.Name); err != nil {
			v.bad(p+".name", n.Name, "%v", err)
		} else if notifiers[n.Name] {
			v.errf(p+".name", "duplicate %q", n.Name)
		}
		notifiers[n.Name] = true
		n.validate(v, p)
	}

	if len(c.Targets) == 0 {
		v.errf("targets", "at least one target is required")
	}
	targets := map[string]bool{}
	for i := range c.Targets {
		t := &c.Targets[i]
		p := fmt.Sprintf("targets[%d]", i)
		if err := CheckName(t.Name); err != nil {
			v.bad(p+".name", t.Name, "%v", err)
		} else if targets[t.Name] {
			v.errf(p+".name", "duplicate %q", t.Name)
		}
		targets[t.Name] = true

		chain := ChainMain // of the default references
		if t.Node == (Endpoint{}) {
			if c.Detected == nil {
				d := env.Detect()
				c.Detected = &d
			}
			t.Node = Endpoint{Kind: KindBitcoind, URL: c.Detected.URL, CookieFile: c.Detected.CookieFile}
			chain = c.Detected.Chain
		} else if t.Node.Kind == KindBitcoind {
			chain = portChain(t.Node.URL)
		}
		if t.References == nil {
			t.References, t.DefaultRefs = DefaultReferences(chain), true
		}
		t.Node.validate(v, p+".node", NodeKinds, c)
		seen := map[string]bool{t.Node.URL: true}
		for j := range t.References {
			r := &t.References[j]
			rp := fmt.Sprintf("%s.references[%d]", p, j)
			r.validate(v, rp, ReferenceKinds, c)
			if r.TorControl != "" {
				v.errf(rp+".tor_control", "only the node may have one")
			}
			if seen[r.URL] {
				v.errf(rp+".url", "duplicate of the node or another reference")
			}
			seen[r.URL] = true
			r.NodeHost = r.Kind == KindEsplora && sameHost(t.Node.URL, r.URL)
		}
		if t.ReferenceOutlier == nil {
			t.ReferenceOutlier = new(uint64)
			*t.ReferenceOutlier = defaultOutlier
		}
		if len(t.References) == 0 {
			v.warns = append(v.warns, p+": no references; lag is measured against the node's own headers only, which can't detect an isolated node")
		} else if !slices.ContainsFunc(t.References, func(r Endpoint) bool { return !r.NodeHost }) {
			v.warns = append(v.warns, p+": every reference is an Esplora server on the node's host, which may follow the node when it is stuck; add an independent one, e.g. https://mempool.space/api")
		}
		t.Alert.validate(v, p+".alert")

		if t.Notify == nil {
			for _, n := range c.Notifiers {
				t.Notify = append(t.Notify, n.Name)
			}
		}
		if len(t.Notify) == 0 {
			v.errf(p+".notify", "at least one notifier is required")
		}
		for _, n := range t.Notify {
			if !notifiers[n] {
				v.errf(p+".notify", "unknown notifier %q", n)
			}
		}
	}
}

// validate checks e and sets its defaults. A .onion host without proxy uses
// the environment's proxy for its URL, else DefaultTorProxy, and gets at
// least 30s per call, capped at c.Interval.
func (e *Endpoint) validate(v *validator, p string, kinds []string, c *Config) {
	if !slices.Contains(kinds, e.Kind) {
		v.bad(p+".kind", e.Kind, "must be one of %v", kinds)
		return
	}
	var proxy *url.URL
	if e.Proxy != "" {
		proxy = checkProxy(v, p+".proxy", e.Proxy)
		if proxy != nil && e.Kind == KindElectrum && proxy.Scheme != "socks5" && proxy.Scheme != "socks5h" {
			v.bad(p+".proxy", e.Proxy, "electrum needs a SOCKS proxy: socks5:// or socks5h://")
			proxy = nil
		}
	}
	u := checkURL(v, p+".url", e.URL, e.Kind, e.AllowInsecure, true)
	if u == nil {
		return
	}
	plain, _ := urlSchemes(e.Kind)
	e.Name = e.Kind + ":" + u.Host
	if IsOnionHost(u.Hostname()) {
		e.Timeout = min(max(c.Timeout, onionTimeout), c.Interval)
		from := ""
		if e.Proxy == "" {
			from = " (environment)"
			var err error
			// nil for electrum's tcp://: the variables are for http(s)
			if proxy, err = http.ProxyFromEnvironment(&http.Request{URL: u}); err != nil {
				v.errf(p+".url", "invalid proxy in the environment (HTTP_PROXY / HTTPS_PROXY)")
				return
			}
		}
		if proxy == nil && e.Proxy == "" {
			e.Proxy, e.DefaultProxy, from = DefaultTorProxy, true, ""
			proxy, _ = url.Parse(DefaultTorProxy)
		}
		// Plain http is fine only up to a local proxy: from there, Tor
		// encrypts. A remote proxy would see the RPC credentials.
		if proxy != nil && u.Scheme == plain && !e.AllowInsecure && !IsLoopback(proxy.Hostname()) {
			v.bad(p+".url", e.URL, "plain %s to .onion needs a loopback proxy; %q%s would see the RPC credentials. Use a local Tor, or set allow_insecure: true if that network is trusted",
				plain, redactURL(proxy.String()), from)
		}
	} else if proxy != nil && u.Scheme == plain && !e.AllowInsecure && !IsLoopback(proxy.Hostname()) {
		// Plain http is allowed for loopback hosts, but a proxy set here is
		// used for them too, and would see (and could change) the traffic.
		// The environment's proxy skips loopback hosts.
		v.bad(p+".proxy", e.Proxy, "plain %s url needs a loopback proxy; this one would see the RPC credentials and heights. Use https, a local proxy, or allow_insecure: true if that network is trusted", plain)
	}

	if e.TorControl != "" {
		if !IsOnionHost(u.Hostname()) {
			v.bad(p+".tor_control", e.TorControl, "only for a .onion url: it makes the local Tor fetch the onion service's address data again")
		} else if _, err := torctl.New(e.TorControl); err != nil {
			v.bad(p+".tor_control", e.TorControl, "%v", err)
		}
	}

	switch e.Kind {
	case KindBitcoind:
		e.CookieFile = ExpandHome(e.CookieFile)
		e.HideCookie = e.CookieFile != "" && !ShownPath(e.CookieFile)
		if e.CookieFile != "" && !filepath.IsAbs(e.CookieFile) {
			v.badPath(p+".cookie_file", e.CookieFile, "cookie")
		} else if _, err := os.Stat(e.CookieFile); e.CookieFile != "" && errors.Is(err, fs.ErrNotExist) {
			shown := "(path not shown: it may be the secret itself)"
			if ShownPath(e.CookieFile) {
				shown = e.CookieFile
			}
			// bitcoind writes it on start, so this may fix itself.
			v.warns = append(v.warns, fmt.Sprintf("%s.cookie_file: %s does not exist; bitcoind is not started yet or its datadir is elsewhere. For a remote node, use username and password_file", p, shown))
		}
		hasUser := e.Username != ""
		switch {
		case e.CookieFile != "" && hasUser:
			v.errf(p, "set either cookie_file or username, not both")
		case e.CookieFile == "" && !hasUser:
			v.errf(p, "auth required: cookie_file, or username with password_file/password_env")
		case hasUser:
			e.Password = v.secret(p+".password", e.PasswordFile, e.PasswordEnv, e.Password)
		}
	case KindEsplora, KindElectrum:
		if e.CookieFile != "" || e.Username != "" || e.PasswordFile != "" || e.PasswordEnv != "" {
			v.errf(p, "%s takes no auth fields", e.Kind)
		}
	}
}

func (a *Alert) validate(v *validator, p string) {
	if a.Threshold == nil { // the balanced preset
		a.Threshold = new(uint64)
		*a.Threshold = defaultThreshold
		if a.RecoverThreshold == nil {
			a.RecoverThreshold = new(uint64)
			*a.RecoverThreshold = defaultRecover
		}
	}
	if a.RecoverThreshold == nil {
		a.RecoverThreshold = a.Threshold
	} else if *a.RecoverThreshold > *a.Threshold {
		v.errf(p+".recover_threshold", "must not exceed threshold (%d)", *a.Threshold)
	}
	if a.For == 0 {
		a.For = defaultFor
	}
	if a.For < 1 || a.For > MaxFor {
		v.errf(p+".for", "must be between 1 and %d", MaxFor)
	}
	if a.DownFor == 0 {
		a.DownFor = a.For
	}
	if a.DownFor < 1 || a.DownFor > MaxFor {
		v.errf(p+".down_for", "must be between 1 and %d", MaxFor)
	}
	if a.Repeat < 0 || a.Repeat > 0 && a.Repeat < MinRepeat {
		v.errf(p+".repeat", "must be 0 (off) or at least %s", MinRepeat)
	}
}

func (n *Notifier) validate(v *validator, p string) {
	if !slices.Contains(NotifierKinds, n.Kind) {
		v.bad(p+".kind", n.Kind, "must be one of %v", NotifierKinds)
		return
	}
	var proxy *url.URL
	if n.Proxy != "" {
		proxy = checkProxy(v, p+".proxy", n.Proxy)
	}
	switch n.Kind {
	case KindTelegram:
		if err := CheckChatID(n.ChatID); err != nil {
			v.bad(p+".chat_id", n.ChatID, "%v", err)
		}
		if n.APIURL == "" {
			n.APIURL = DefaultTelegramAPI
		} else if u := checkURL(v, p+".api_url", n.APIURL, n.Kind, false, false); u != nil && u.Scheme == "http" && proxy != nil && !IsLoopback(proxy.Hostname()) {
			// The proxy is used for loopback too, and would see the token.
			v.bad(p+".proxy", n.Proxy, "plain http api_url needs a loopback proxy; this one would see the bot token. Use https, or a local proxy")
		}
		n.BotToken = resolveSecret(v, p+".bot_token", n.BotTokenFile, n.BotTokenEnv)
		if err := CheckBotToken(n.BotToken); n.BotToken != "" && err != nil {
			v.errf(p+".bot_token", "%v", err)
		}
	}
}

// ShownPath reports whether a *_file or cookie_file value may appear in
// messages: a secret pasted in its place must not end up in an error, a
// terminal or the journal. It must look like a path (a "/", no ":", and a
// "." or a leading "~" or "$"; tokens and cookies hold a ":", base64
// passwords have none of the others), or its directory must exist.
func ShownPath(p string) bool {
	if strings.Contains(p, ":") || !strings.Contains(p, "/") {
		return false
	}
	if strings.Contains(p, ".") || strings.HasPrefix(p, "~") || strings.HasPrefix(p, "$") {
		return true
	}
	d := filepath.Dir(p)
	fi, err := os.Stat(d)
	return d != "/" && filepath.IsAbs(d) && err == nil && fi.IsDir()
}

// FileErr is err without the path, unless ShownPath allows it.
func FileErr(file string, err error) string {
	var pe *fs.PathError
	if ShownPath(file) || !errors.As(err, &pe) {
		return err.Error()
	}
	return pe.Op + ": " + pe.Err.Error() + " (path not shown: it may be the secret itself)"
}

// badPath reports a file path that is not absolute; see ShownPath.
func (v *validator) badPath(path, value, what string) {
	if ShownPath(value) {
		v.bad(path, value, "must be an absolute path or start with ~/")
		return
	}
	hint := ""
	if tokenRE.MatchString(value) {
		hint = "; it looks like the bot token itself"
	}
	v.errf(path, "must be the path of a file holding the %s (absolute or ~/…), not the %s itself (value not shown)%s", what, what, hint)
}

// CheckEndpoint validates and defaults e as Load does a target's node
// (kinds NodeKinds) or reference (ReferenceKinds), in a config with the
// default interval and timeout. e.Password is used as given: password_file
// and password_env are not read. what names e in errors, e.g. "node".
func CheckEndpoint(e Endpoint, what string, kinds []string) (Endpoint, []string, error) {
	v := &validator{given: true}
	e.validate(v, what, kinds, &Config{Interval: defaultInterval, Timeout: DefaultTimeout})
	return e, v.warns, errors.Join(v.errs...)
}

// CheckProxy is Load's check of a proxy URL. what names it in errors, e.g.
// "-telegram-proxy".
func CheckProxy(raw, what string) error {
	v := &validator{}
	checkProxy(v, what, raw)
	return errors.Join(v.errs...)
}

// CheckName is Load's check of a target or notifier name.
func CheckName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("must match %s", nameRE)
	}
	return nil
}

// CheckChatID is Load's check of a Telegram chat_id.
func CheckChatID(id string) error {
	if !chatIDRE.MatchString(id) {
		return errors.New("must be a numeric chat id or @channelname")
	}
	return nil
}

// CheckBotToken is Load's check of a non-empty Telegram bot token: it goes
// into the API URL's path.
func CheckBotToken(t Secret) error {
	if strings.ContainsAny(string(t), " \t\r\n/?#") {
		return errors.New("contains invalid characters")
	}
	return nil
}

// secret is resolveSecret, or the secret given in the struct if v.given.
func (v *validator) secret(p, file, env string, given Secret) Secret {
	if !v.given {
		return resolveSecret(v, p, file, env)
	}
	if given == "" {
		v.errf(p, "required")
	}
	return given
}

// resolveSecret reads a secret from exactly one of file or env. Secret
// values never appear in errors or warnings.
func resolveSecret(v *validator, p, file, env string) Secret {
	switch {
	case file != "" && env != "":
		v.errf(p, "set either %s_file or %s_env, not both", base(p), base(p))
		return ""
	case file != "":
		if file = ExpandHome(file); !filepath.IsAbs(file) {
			v.badPath(p+"_file", file, "secret")
			return ""
		}
		b, err := fsx.ReadSmall(file, maxSecretSize)
		switch {
		case errors.Is(err, fsx.ErrTooLarge):
			v.errf(p+"_file", "larger than %d bytes", maxSecretSize)
			return ""
		case err != nil:
			v.errf(p+"_file", "%s", FileErr(file, err))
			return ""
		}
		// group access is fine: a dedicated service group
		if fi, err := os.Stat(file); err == nil && fi.Mode().Perm()&0o007 != 0 {
			v.warns = append(v.warns, fmt.Sprintf("%s_file: %s is accessible by others (mode %v); chmod o-rwx it", p, file, fi.Mode().Perm()))
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			v.errf(p+"_file", "%s is empty", file)
		}
		return Secret(s)
	case env != "":
		if !envRE.MatchString(env) {
			v.errf(p+"_env", "must be the name of an environment variable, not the secret itself (value not shown)")
			return ""
		}
		s, ok := os.LookupEnv(env)
		if s = strings.TrimSpace(s); !ok || s == "" {
			if envShownRE.MatchString(env) {
				v.errf(p+"_env", "environment variable %s is not set or empty", env)
			} else {
				v.errf(p+"_env", "the environment variable is not set or empty (name not shown: it may be the secret itself)")
			}
		}
		return Secret(s)
	default:
		v.errf(p, "set %s_file or %s_env", base(p), base(p))
		return ""
	}
}

// urlSchemes are the URL schemes of kind: plain and, if it has one,
// encrypted. electrum is tcp:// only, as electrs serves no TLS.
func urlSchemes(kind string) (plain, tls string) {
	if kind == KindElectrum {
		return "tcp", ""
	}
	return "http", "https"
}

// checkURL validates a URL of kind: absolute, one of its urlSchemes, a valid
// host, no credentials, and plain only for loopback hosts unless
// allowInsecure. endpoint is set for nodes and references: they have
// allow_insecure, and plain http to .onion hosts is fine for them through a
// local proxy (Tor encrypts; the caller checks the proxy). Errors show the
// URL with userinfo redacted, and never url.Parse's error for raw, which
// quotes the input.
func checkURL(v *validator, p, raw, kind string, allowInsecure, endpoint bool) *url.URL {
	plain, tls := urlSchemes(kind)
	if tls == "" {
		u, shown := parseURL(v, p, raw, "add "+plain+"://")
		switch {
		case u == nil:
			return nil
		case u.Scheme != plain || u.Host == "" || u.Port() == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "":
			v.bad(p, shown, "must be %s://host:port", plain)
			return nil
		}
		if n, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || n == 0 {
			v.bad(p, shown, "port must be 1-65535")
			return nil
		}
		return checkHost(v, p, u, shown, plain, "set allow_insecure: true if the network is trusted (e.g. LAN, WireGuard)", allowInsecure, endpoint)
	}
	u, shown := parseURL(v, p, raw, "add http:// or https://")
	if u == nil {
		return nil
	}
	if u.Scheme != plain && u.Scheme != tls || u.Host == "" {
		v.bad(p, shown, "must be an absolute http(s) URL")
		return nil
	}
	return checkHost(v, p, u, shown, plain, "use https or set allow_insecure: true (e.g. LAN)", allowInsecure, endpoint)
}

// checkHost is checkURL's check of u's credentials and host. fix tells how
// to avoid the plain scheme.
func checkHost(v *validator, p string, u *url.URL, shown, plain, fix string, allowInsecure, endpoint bool) *url.URL {
	host := u.Hostname()
	switch {
	case u.User != nil:
		v.bad(p, shown, "must not contain credentials; use the auth fields")
	case badHost(host) != "":
		v.bad(p, shown, "%s", badHost(host))
	case IsOnionHost(host) && badOnion(host) != "":
		v.bad(p, shown, "%s", badOnion(host))
	case u.Scheme == plain && !allowInsecure && !IsLoopback(host) && endpoint && !IsOnionHost(host):
		v.bad(p, shown, "plain %s is only allowed for loopback and .onion hosts; %s", plain, fix)
	case u.Scheme == plain && !IsLoopback(host) && !endpoint:
		v.bad(p, shown, "plain http is only allowed for loopback hosts; use https")
	default:
		return u
	}
	return nil
}

// checkProxy validates a proxy URL: one of proxySchemes, a host and an
// optional port, nothing else. Proxy credentials are not supported. It
// returns nil if raw is invalid.
func checkProxy(v *validator, p, raw string) *url.URL {
	u, shown := parseURL(v, p, raw, "e.g. "+DefaultTorProxy)
	switch {
	case u == nil:
	case !slices.Contains(proxySchemes, u.Scheme):
		v.bad(p, shown, "scheme must be one of %v", proxySchemes)
	case u.User != nil:
		v.bad(p, shown, "must not contain credentials; proxy authentication is not supported")
	case u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "":
		v.bad(p, shown, "must be scheme://host:port, e.g. %s", DefaultTorProxy)
	case badHost(u.Hostname()) != "":
		v.bad(p, shown, "%s", badHost(u.Hostname()))
	default:
		return u
	}
	return nil
}

// parseURL parses raw, or reports why it can't and returns nil. shown is raw
// with userinfo redacted; example tells how to fix a missing scheme.
func parseURL(v *validator, p, raw, example string) (u *url.URL, shown string) {
	if raw == "" {
		v.errf(p, "required")
		return nil, ""
	}
	shown = redactURL(raw)
	if !schemeRE.MatchString(raw) {
		v.bad(p, shown, "missing scheme; %s", example)
		return nil, shown
	}
	u, err := url.Parse(raw)
	if err != nil {
		v.bad(p, shown, "%s", parseError(shown))
		return nil, shown
	}
	return u, shown
}

// redactURL replaces userinfo with REDACTED. It works on unparsable input
// too: everything after "scheme://" (or from the start) up to the last "@"
// goes, as a password may contain any character, including "/" and "@".
func redactURL(raw string) string {
	at := strings.LastIndex(raw, "@")
	if at < 0 {
		return raw
	}
	start := len(schemeRE.FindString(raw[:at]))
	return raw[:start] + "REDACTED" + raw[at:]
}

// parseError says why the redacted URL shown does not parse. If it parses,
// the problem is in the redacted part.
func parseError(shown string) string {
	var ue *url.Error
	if _, err := url.Parse(shown); errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return "invalid URL; credentials (user:pass@) are not allowed"
}

// badHost says why host is neither an IP address nor a DNS name, or "".
func badHost(host string) string {
	if host == "" {
		return "missing host name, e.g. 127.0.0.1"
	}
	if net.ParseIP(host) != nil {
		return ""
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return fmt.Sprintf("invalid character %q in host name", string(c))
		}
	}
	return ""
}

// ExpandHome replaces a leading "~/" with the user's home directory.
func ExpandHome(p string) string {
	if !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p // the later stat/read reports the unusable path
	}
	return filepath.Join(home, p[2:])
}

// sameHost reports whether URLs a and b name the same host, counting all
// loopback addresses as one.
func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return false
	}
	ha, hb := strings.ToLower(ua.Hostname()), strings.ToLower(ub.Hostname())
	return ha != "" && (ha == hb || IsLoopback(ha) && IsLoopback(hb))
}

// IsOnionHost tells whether host is a .onion name, a trailing dot (fully
// qualified) included.
func IsOnionHost(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".onion")
}

// badOnion says why the .onion host is not a valid v3 onion address, or "".
// A v3 address is base32(pubkey[32] | checksum[2] | version 3), with
// checksum = SHA3-256(".onion checksum" | pubkey | version)[:2], so typos
// are caught here instead of as a Tor timeout.
func badOnion(host string) string {
	labels := strings.Split(strings.ToUpper(strings.TrimSuffix(host, ".")), ".")
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(labels[len(labels)-2])
	if err != nil || len(b) != 35 || b[34] != 3 {
		return "not a v3 onion address (56 base32 characters before .onion)"
	}
	sum := sha3.Sum256(slices.Concat([]byte(".onion checksum"), b[:32], b[34:]))
	if !bytes.Equal(sum[:2], b[32:34]) {
		return "onion address checksum mismatch; check it for typos"
	}
	return ""
}

// IsLoopback tells whether host is localhost (in any case) or a loopback IP.
func IsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func base(p string) string { return p[strings.LastIndex(p, ".")+1:] }

// DefaultConfigDir is $XDG_CONFIG_HOME, falling back to ~/.config, on every
// OS. os.UserConfigDir is not used: on macOS it is ~/Library/Application
// Support, which the docs don't mention.
func DefaultConfigDir() (string, error) { return xdgDir("XDG_CONFIG_HOME", ".config") }

// DefaultConfigPath is node-tracker/config.yaml in DefaultConfigDir.
func DefaultConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "node-tracker", "config.yaml"), nil
}

// DefaultStatePath is $XDG_STATE_HOME/node-tracker/state.json, falling back
// to ~/.local/state/node-tracker/state.json.
func DefaultStatePath() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "node-tracker", "state.json"), nil
}

// xdgDir is the XDG base directory in env, or ~/fallback if env is unset or
// not absolute (the spec says to ignore relative paths).
func xdgDir(env, fallback string) (string, error) {
	if dir := os.Getenv(env); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, fallback), nil
}
