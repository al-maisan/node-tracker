package l2

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// Everything in this file was read from Ethereum on 2026-12-29 at block
// ~26735900. Storage slots are from the source code that Sourcify matches to
// the deployed implementations. An upgrade changes an implementation or a
// configuration, and then the guard answers CANNOT_TELL until a person has
// checked the new contracts and changed this file.

type kind int

const (
	superRoot kind = iota // OP Stack, one game covers several chains
	aggregate             // Base's own games, one chain
	arbitrum
)

type spec struct {
	name   string
	chain  uint64
	kind   kind
	system string // what the proof system rests on, in plain words
	ring   uint64 // blocks that the chain's EIP-2935 contract keeps

	contracts []contract
	registry  eth.Address
	factory   eth.Address
	gameType  uint32
	gameImpl  eth.Address
	gameArgs  []byte // configuration at the end of a super root game's code
	extraLen  int    // of an aggregate game
	delay     uint64 // seconds; a constant of Base's registry, stored by OP's
	since     uint64 // when the first game of gameImpl was made: only a hint where to look

	genesisBlock, genesisTime, blockTime uint64 // hints: which block a super root means

	// normal is how long acceptance takes at most while all is well; for
	// Arbitrum, how far apart confirmations are.
	normal time.Duration

	outbox        eth.Address
	confirmBlocks uint64 // hint: L1 blocks from an assertion to its confirmation
}

// contract is a pinned proxy: its code, its implementation and its wiring.
type contract struct {
	name        string
	addr        eth.Address
	code        eth.Hash
	impl, impl2 eth.Address // none for a contract without proxy
	fields      []field
}

// field is part of a storage word: size bytes, skip bytes from the right.
type field struct {
	slot       eth.Hash
	skip, size int
	want       *eth.Hash // nil: only read
	pause      bool      // the time at which a pause started
}

func (f field) cut(w eth.Hash) (out eth.Hash) {
	copy(out[32-f.size:], w[32-f.skip-f.size:32-f.skip])
	return out
}

const (
	slotBlacklist    = 5   // AnchorStateRegistry.disputeGameBlacklist
	slotRespected    = 6   // respectedGameType (4), retirementTimestamp (8), OP: ethLockbox (20)
	slotDelay        = 7   // disputeGameFinalityDelaySeconds, OP only
	slotGames        = 103 // DisputeGameFactory._disputeGames
	slotGameList     = 104 // DisputeGameFactory._disputeGameList
	slotWasRespected = 9   // SuperFaultDisputeGame.wasRespectedGameTypeWhenCreated
	slotStartBlock   = 2   // AggregateVerifier.startingOutputRoot.l2SequenceNumber
	pauseExpiry      = 7_884_000
)

func number(b []byte) uint64 { return binary.BigEndian.Uint64(b) }

// number32 reads a uint256 that should be small.
func number32(h eth.Hash) uint64 {
	for _, b := range h[:24] {
		if b != 0 {
			return math.MaxUint64
		}
	}
	return number(h[24:])
}

func want(b []byte) *eth.Hash {
	var h eth.Hash
	copy(h[32-len(b):], b)
	return &h
}

func bin(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err) // constant input
	}
	return b
}

func addr(s string) eth.Address { return eth.Address(bin(s)) }

func holds(slot uint64, skip int, a eth.Address) field {
	return field{slot: word(slot), skip: skip, size: 20, want: want(a[:])}
}

func paused(id eth.Address, slot uint64) field {
	return field{slot: inMap(addrWord(id), slot), pause: true}
}

var (
	cloneHead = bin("36602c57343d527f9e4ac34f21c619cefc926c8bd93b54bf5a39c7ab2127a895af1cc0691d7e3dff593da1005b363d3d373d3d3d3d61")

	// Three builds of the OP Stack's Proxy.sol, and Base's own.
	proxyOld  = eth.Hash(bin("1f958654ab06a152993e7a0ae7b6dbb0d4b19265cc9337b8789fe1353bd9dc35"))
	proxyBase = eth.Hash(bin("7d1cd19d713c8d64bf663f4168250abfbf690dbb6214c25bf757fee383816914"))
	proxyNew  = eth.Hash(bin("fa8c9db6c6cab7108dea276f4cd09d575674eb0852c0fa3187e59e98ef977998"))
	proxyOwn  = eth.Hash(bin("33920c8270353487e486debc0d8ddbb187fa86727f2daf412d794589e6f26cb5"))

	// OP Mainnet and Unichain share all but the portal.
	opRegistry = addr("c004d3d0ead9d2f9cdf4f59704c869aca139b52e")
	opFactory  = addr("eab7de19b50083c1a7b95e01ff19ace614c83536")
	opLockbox  = addr("28cac9a54b762422239bac2698ce7afc72280624")
	opConfig   = addr("95703e0982140d16f8eba6d158fccede42f04a4c")

	basePortal   = addr("49048044d57e1c92a77f79988d21fa8faf74e97e")
	baseRegistry = addr("909f6cf47ed12f010a796527f562bfc26c7f4e72")
	baseFactory  = addr("43edb88c4b80fdd2adff2412a7bebf9df42cb40e")
	baseSystem   = addr("73a79fab69143498ed3712e519a88a918e1f4072")
	baseConfig   = addr("b535ff7f118260a952ce65e7ff41b1743de8ee6c")

	arbRollup = addr("4dceb440657f21083db8add07665f8ddbe1dcfc0")
	arbOutbox = addr("0b9857ae2d4a3dbe74ffe1d7df045bb7f96e4840")
)

func opStack(name string, chain uint64, portal eth.Address, portalCode eth.Hash) *spec {
	return &spec{
		name: name, chain: chain, kind: superRoot, ring: 8191,
		system: "Its fault proofs: a wrong root stands if nobody challenges it within the 3.5-day clock and the guardian does not stop it in the 3.5 days after.",
		contracts: []contract{
			{name: "portal", addr: portal, code: portalCode, impl: addr("3fdbe48f21e9509f815c7482ab213c16403cd414"),
				fields: []field{holds(62, 0, opRegistry), holds(63, 0, opLockbox)}},
			{name: "registry", addr: opRegistry, code: proxyNew, impl: addr("b11be60743211fde36786e4a27f07fab11f94165"),
				fields: []field{holds(1, 0, opFactory), holds(slotRespected, 12, opLockbox),
					{slot: word(slotRespected), size: 4, want: want([]byte{9})}, {slot: word(slotDelay)}}},
			{name: "factory", addr: opFactory, code: proxyNew, impl: addr("72b971717e088b59f26d4236be222adb6acd393b"),
				fields: []field{{slot: word(slotGameList)}}},
			{name: "lockbox", addr: opLockbox, code: proxyNew, impl: addr("406948c860f07b24ad910f9c48c2677cc7eb78d1"),
				fields: []field{holds(3, 0, opConfig)}},
			{name: "superchain config", addr: opConfig, code: proxyNew, impl: addr("a303a644cfbc0c34f6a9dbeafdeba4c967ea01e7"),
				fields: []field{paused(eth.Address{}, 1), paused(opLockbox, 1)}},
		},
		registry: opRegistry, factory: opFactory, gameType: 9,
		normal:   8 * 24 * time.Hour, // 7 days and a margin
		gameImpl: addr("4deb67dffb9030d8cbf8f067df7b1a99db4cb7e8"),
		// The fault proof program, its virtual machine, the registry, the bond
		// contract and no chain id.
		gameArgs: bin("034589520fac03115a1d2f1dc8ae3632c15593d4b084a6bbb985966f20fed93d" +
			"acc005dcd857b401e4732e6f7837135a22825cfa" + "c004d3d0ead9d2f9cdf4f59704c869aca139b52e" +
			"1b6dbf05eaf22d4e70dc993e8a19dd9f3dcb3162" + "0000000000000000000000000000000000000000000000000000000000000000"),
	}
}

var specs = func() map[uint64]*spec {
	op := opStack("OP Mainnet", 10, addr("beb5fc579115071764c7423a4f12edde41f106ed"), proxyOld)
	op.genesisBlock, op.genesisTime, op.blockTime = 105235063, 1686068903, 2
	uni := opStack("Unichain", 130, addr("0bd48f6b86a26d3a217d0fa6ffe2b491b956a7a2"), proxyNew)
	uni.genesisTime, uni.blockTime = 1730748359, 1

	base := &spec{
		name: "Base", chain: 8453, kind: aggregate, ring: 8191,
		system: "Its proof system: ONE proof is enough, from secure hardware (TEE) or zero knowledge (ZK). With one proof a root stands after 5 days, with both after 1 day, unless someone proves it wrong or Base's guardian stops it. There is no further delay.",
		contracts: []contract{
			{name: "portal", addr: basePortal, code: proxyBase, impl: addr("03863ab7f64b733cff85c8ff44a86601c568ca70"),
				fields: []field{holds(62, 0, baseRegistry)}},
			{name: "registry", addr: baseRegistry, code: proxyNew, impl: addr("4483f964f6711cb55f633820ed174e780369b99d"),
				fields: []field{holds(0, 2, baseSystem), holds(1, 0, baseFactory),
					{slot: word(slotRespected), size: 4, want: want([]byte{2, 0x6d})}}},
			{name: "factory", addr: baseFactory, code: proxyNew, impl: addr("94eab8f73fd83407d26c006d159923760d483029"),
				fields: []field{{slot: word(slotGameList)}}},
			{name: "system config", addr: baseSystem, code: proxyBase, impl: addr("56ca4f4f5ba9b42d360b48429e8c4a60c5a0795d"),
				fields: []field{holds(108, 0, baseConfig), {slot: named("systemconfig.optimismportal"), size: 32, want: want(basePortal[:])}}},
			{name: "superchain config", addr: baseConfig, code: proxyOwn, impl: addr("c4ceeb264fa35a022e470acc3c6a522308f3ec02"),
				fields: []field{paused(eth.Address{}, 0), paused(basePortal, 0)}},
			// Two contradicting proofs switch a verifier off.
			{name: "TEE verifier", addr: addr("1fba0c57b07af804a9717e51dec9cc27fbc12228"),
				code:   eth.Hash(bin("d25d5ec334127e582a953dc9a1379729cd8811958a3d6fe2db94787e35162d89")),
				fields: []field{{slot: word(0), size: 1, want: new(eth.Hash)}}},
			{name: "ZK verifier", addr: addr("b88d95bdf6972508942d184866890c1834219b75"),
				code:   eth.Hash(bin("480a7913806acf39abdd1c7907e718e87734b04691291ccd2b859d93d7e3fcad")),
				fields: []field{{slot: word(0), size: 1, want: new(eth.Hash)}}},
		},
		registry: baseRegistry, factory: baseFactory, gameType: 621,
		normal:   6 * 24 * time.Hour, // 5 days and a margin
		gameImpl: addr("25bc6cc6b8731d038d87c5ca1cb707f16f927f46"),
		since:    1796668559, // game 27941
		extraLen: 52 + 20*32, // SLOW_BLOCK_INTERVAL 600 / SLOW_INTERMEDIATE_BLOCK_INTERVAL 30
	}

	arb := &spec{
		name: "Arbitrum One", chain: 42161, kind: arbitrum, ring: 393_168,
		system: "Its fraud proofs (BoLD): a wrong assertion stands if nobody challenges it for 45,818 Ethereum blocks (about 6.4 days). The contracts' owner can also confirm one at once.",
		contracts: []contract{
			{name: "rollup", addr: arbRollup, code: eth.Hash(bin("5961c8c303762fe3bdc69d0df28db034e475e46ef4e3582c632eaaa51314ce29")),
				impl: addr("7fc126ff51183a78c5e0437467f325f661d8df17"), impl2: addr("6490ba0a60cc7d3a59c9eee135d9eed24553a60d"),
				fields: []field{holds(108, 0, arbOutbox), {slot: word(51), size: 1, want: new(eth.Hash)},
					// wasmModuleRoot: the program that the fraud proofs prove
					{slot: word(104), size: 32, want: want(bin("c10cd7ec6acaf1c441a3f6bd0900ad20f15855ba775a96f1939118cbc629dc97"))}}},
			{name: "outbox", addr: arbOutbox, code: eth.Hash(bin("8736329b580cfc0c0c39ee6700515e0bc51652afb614640db9e34a5d784933e8")),
				impl:   addr("3fff9bdc3ce99d3d587b0d06aa7c4a10075193b4"),
				fields: []field{holds(0, 0, arbRollup)}},
		},
		outbox: arbOutbox, confirmBlocks: 45_818,
		normal: 24 * time.Hour,
	}
	return map[uint64]*spec{10: op, 130: uni, 8453: base, 42161: arb}
}()
