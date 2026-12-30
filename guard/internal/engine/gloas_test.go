package engine

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

func realBlock(t *testing.T, file string) *eth.Block {
	t.Helper()
	b, err := os.ReadFile("../../testdata/gloas/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Block struct {
			eth.Header
			Txs []*eth.Tx `json:"transactions"`
		}
		Receipts []*eth.Receipt
	}
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	for _, x := range r.Block.Txs {
		if err := x.Seal(); err != nil {
			t.Fatal(err)
		}
	}
	out, err := eth.NewBlock(r.Block.Hash, &r.Block.Header, r.Block.Txs, r.Receipts)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return out
}

// Real blocks before and after the fork: their hashes and both roots check,
// and an EIP-7708 log is never a token or a second payment.
func TestRealGloasBlocks(t *testing.T) {
	if l := realBlock(t, "hoodi-block-4219716.json"); l.Header.SlotNumber != nil {
		t.Error("slotNumber before the fork")
	}
	top, internal := 0, 0
	for _, file := range []string{"hoodi-block-4219717.json", "hoodi-block-4220018.json", "hoodi-withheld-4310166.json"} {
		b := realBlock(t, file)
		if b.Header.SlotNumber == nil || b.Header.BlockAccessListHash == nil {
			t.Errorf("%s lacks the new header fields", file)
		}
		for i, r := range b.Receipts {
			tx := b.Txs[i]
			for k, l := range r.Logs {
				if l.Address != ethLogAddress {
					continue
				}
				to, amount := eth.Address(l.Topics[2][12:]), new(big.Int).SetBytes(l.Data)
				at := uint64(r.FirstLog + k)
				js := fmt.Sprintf(`{"chain_id":560048,"asset":"%s","tx_hash":"%s","log_index":%d,"to":"%s","amount":"%s"}`, l.Address, tx.ID, at, to, amount)
				if _, err := ParseClaim([]byte(js)); err == nil {
					t.Error("the ETH log address passed as a token")
				}
				token := eth.Address{1}
				if v, _, _ := judge(&Claim{ChainID: 560048, TxHash: tx.ID, LogIndex: &at, To: to, token: &token, amount: amount}, b, i); v != False {
					t.Errorf("an ETH log judged %s as a token transfer", v)
				}
				v, _, id := judge(&Claim{ChainID: 560048, Asset: "ETH", TxHash: tx.ID, To: to, amount: amount}, b, i)
				if k == 0 && tx.To != nil && tx.Value.Sign() > 0 {
					top++
					if want := fmt.Sprintf("560048:%s:eth", tx.ID); v != Proven || id != want {
						t.Errorf("transaction %s: %s %s", tx.ID, v, id)
					}
				} else {
					internal++
				}
			}
		}
	}
	if top == 0 || internal == 0 {
		t.Errorf("the samples hold %d top-level and %d internal ETH logs", top, internal)
	}
}
