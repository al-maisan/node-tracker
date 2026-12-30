module github.com/al-maisan/node-tracker/guard

go 1.26.8

require (
	github.com/al-maisan/node-tracker v0.0.0
	github.com/consensys/gnark-crypto v0.22.0
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	golang.org/x/crypto v0.61.0
)

require (
	github.com/bits-and-blooms/bitset v1.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace github.com/al-maisan/node-tracker => ../
