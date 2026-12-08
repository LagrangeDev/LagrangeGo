package crypto

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"testing"
)

func TestComputeBlockSha1(t *testing.T) {
	// Independent SHA1 compression vectors for ASCII 'a', encoded as the
	// five little-endian native state words, without padding.
	for _, fixture := range []struct {
		blockSize int
		states    []string
	}{
		{64, []string{
			"eb6849da1f7c372e528f4e88eb4b5283bdbd4ee7",
			"4929a00b382871dee5769e6881f85b884434ba17",
		}},
		{1 << 20, []string{
			"0a560be70dd43f123a08f3519016b87dfc0a1eb6",
			"d7a690d1b94baf0819425a2fd7530988754204d2",
		}},
	} {
		blockSize := fixture.blockSize
		for _, size := range []int{0, 1, blockSize - 1, blockSize, blockSize + 1, 2*blockSize - 1, 2 * blockSize, 2*blockSize + 1} {
			t.Run(fmt.Sprintf("block_%d/size_%d", blockSize, size), func(t *testing.T) {
				data := bytes.Repeat([]byte{'a'}, size)
				reader := bytes.NewReader(data)
				if _, err := reader.Seek(int64(size/2), io.SeekStart); err != nil {
					t.Fatal(err)
				}
				got := ComputeBlockSha1(reader, blockSize)
				wantCount := max(1, (size+blockSize-1)/blockSize)
				if len(got) != wantCount {
					t.Fatalf("got %d entries, want %d", len(got), wantCount)
				}
				for i, state := range got[:len(got)-1] {
					if hex.EncodeToString(state) != fixture.states[i] {
						t.Errorf("state %d: got %x, want %s", i, state, fixture.states[i])
					}
				}
				digest := sha1.Sum(data)
				if !bytes.Equal(got[len(got)-1], digest[:]) {
					t.Errorf("final digest: got %x, want %x", got[len(got)-1], digest)
				}
				if offset, err := reader.Seek(0, io.SeekCurrent); err != nil || offset != 0 {
					t.Fatalf("reader offset=%d, err=%v", offset, err)
				}
			})
		}
	}
}
