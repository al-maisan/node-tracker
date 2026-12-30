package beacon

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const gloasDir = "../../testdata/gloas/" // recorded from public Hoodi and Sepolia nodes

func gloasFile(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile(gloasDir + name)
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func gloasStore(t *testing.T, net, bootstrap string) (*Store, *Bootstrap) {
	t.Helper()
	b, err := os.ReadFile(gloasDir + net)
	if err != nil {
		t.Fatal(err)
	}
	n, err := ParseNetwork(b)
	if err != nil {
		t.Fatal(err)
	}
	var boot struct{ Data Bootstrap }
	gloasFile(t, bootstrap, &boot)
	s := NewStore(n, func() time.Time { return time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC) })
	if err := s.Bootstrap(boot.Data.Header.Beacon.Root(), &boot.Data); err != nil {
		t.Fatalf("%s: %v", bootstrap, err)
	}
	return s, &boot.Data
}

func TestRealFollowAcrossFork(t *testing.T) {
	for _, c := range []struct {
		net, boot, updates string
		next               uint64
	}{
		{"net-hoodi.json", "hoodi-bootstrap-fulu-4595680.json", "hoodi-updates-560.json", 564},
		{"net-sepolia.json", "sepolia-bootstrap-fulu-11296736.json", "sepolia-updates-1378.json", 1381},
	} {
		s, _ := gloasStore(t, c.net, c.boot)
		var us []struct{ Data Update }
		gloasFile(t, c.updates, &us)
		for i := range us {
			if _, err := s.Apply(&us[i].Data); err != nil {
				t.Fatalf("%s update %d: %v", c.net, i, err)
			}
		}
		if f, _ := s.Latest(); s.NextNeeded() != c.next || s.net.epoch(f.Slot) < s.net.gloas {
			t.Errorf("%s: next period %d, latest %+v", c.net, s.NextNeeded(), f)
		}
	}
}

// The first Gloas block, and a finalized block whose own payload never came:
// both finalize the parent payload.
func TestRealParentPayload(t *testing.T) {
	for file, want := range map[string]string{
		"hoodi-bootstrap-fork-4595712.json":      "0x553c36f941bb091b72634d1bdb723ab0ce5e22e8d6c49c0a03268441e45936a8",
		"hoodi-bootstrap-nopayload-4596288.json": "0x4015aec93b91a9d41874aa9798f8502e21363e9907d4f644e58fba3d3b085623",
	} {
		s, _ := gloasStore(t, "net-hoodi.json", file)
		if f, _ := s.Latest(); f.ExecHash.String() != want {
			t.Errorf("%s: %s", file, f.ExecHash)
		}
	}
}

// A real Fulu header, upgraded to the Gloas format as in the specification.
func TestRealFuluHeaderNormalized(t *testing.T) {
	s, b := gloasStore(t, "net-hoodi.json", "hoodi-bootstrap-fulu-4595680.json")
	p := b.Header.Execution
	x := *p
	var branch []Root
	// Siblings of leaf 12 (block_hash) in the 32-leaf payload header.
	branch = append(branch, x.TransactionsRoot, hash2(x.WithdrawalsRoot, u64Leaf(uint64(x.BlobGasUsed))))
	extra := hash2(merkleize(bytesLeaves(x.ExtraData), 0), u64Leaf(uint64(len(x.ExtraData))))
	branch = append(branch, merkleize([]Root{u64Leaf(uint64(x.GasUsed)), u64Leaf(uint64(x.Timestamp)), extra, Root(x.BaseFeePerGas)}, 2))
	var fee Root
	copy(fee[:], x.FeeRecipient[:])
	branch = append(branch, merkleize([]Root{x.ParentHash, fee, x.StateRoot, x.ReceiptsRoot, merkleize(bytesLeaves(x.LogsBloom), 3), x.PrevRandao,
		u64Leaf(uint64(x.BlockNumber)), u64Leaf(uint64(x.GasLimit))}, 3))
	// 13 and 14/15 are ordered as: 13; (14,15); (8..11); (0..7); (16..31).
	branch = append(branch, merkleize([]Root{u64Leaf(uint64(x.ExcessBlobGas))}, 4))
	branch = append(append(make([]Root, 2), branch...), b.Header.Branch...)
	h := Header{Beacon: b.Header.Beacon, BlockHash: &x.BlockHash, Branch: branch}
	if got, err := h.execHash(s.net); err != nil || got != x.BlockHash {
		t.Fatalf("%s, %v", got, err)
	}
	h.Branch[0] = eth.Hash{1}
	if _, err := h.execHash(s.net); err == nil {
		t.Error("padding that is not zero was accepted")
	}
	h.Branch[0], h.BlockHash = Root{}, &x.ParentHash
	if _, err := h.execHash(s.net); err == nil {
		t.Error("a wrong hash was accepted")
	}
}
