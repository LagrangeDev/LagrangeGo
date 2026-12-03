package quic

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/quic"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
)

func TestSliceWireCompatibility(t *testing.T) {
	// Independently encoded with protoc / Python protobuf from the recovered
	// schema. Includes explicit zero root.1, range bounds, 100 and empty 101.
	want, err := hex.DecodeString("08001007182ada06330a0966696c652d7575696412036b6579180020002a146dcd4ce23d88e2ee9568ba546c007c63d9131c1b3a0141a00600aa0600")
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeSlice(File{UUID: "file-uuid", AppID: 7}, 42, "key", 0, []byte("A"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire mismatch\n got %x\nwant %x", got, want)
	}
}

func TestResponseWireCompatibility(t *testing.T) {
	// Independently assembled from wire tags, including non-UTF8 bitmap and
	// storage bytes, fixed32 progress, and 64-bit values above uint32 range.
	wire, err := hex.DecodeString("080910fe0a1880808080802020003001380340dc0bda06350a02696412066f70617175651880808080802020ff81808080202a0480ff0001350000003f3a036b65794001a00607aa060300ff41")
	if err != nil {
		t.Fatal(err)
	}
	var rsp pb.RspBody
	if err := proto.Unmarshal(wire, &rsp); err != nil {
		t.Fatal(err)
	}
	if rsp.AppId != 1406 || rsp.UploadId.Unwrap() != 1<<40 || rsp.ErrorCode.IsNone() || rsp.ErrorCode.Unwrap() != 0 || !rsp.Retryable || rsp.RetryType != 3 || rsp.RetryGapMs != 1500 {
		t.Fatalf("wrong response envelope: %+v", rsp)
	}
	s := rsp.SliceUpload
	if s == nil || !bytes.Equal(s.SliceBitmap, []byte{0x80, 0xff, 0, 1}) || s.Progress != 0.5 || s.NewUKey != "key" || !s.UKeyChanged || s.StorageExtType != 7 || !bytes.Equal(s.StorageExtValue, []byte{0, 0xff, 'A'}) {
		t.Fatalf("wrong upload result: %+v", s)
	}
	if rsp.Field1 != 9 || s.Field1 != "id" || s.Field2 != "opaque" || s.Field3 != 1<<40 || s.Field4 != 1<<40+255 {
		t.Fatalf("unresolved fields were not preserved: %+v %+v", rsp, s)
	}
}

func TestUploadUKeyResponseWire(t *testing.T) {
	// Independent wire fixtures: root.4=0; 107.2="wrong"; 107.7="renewed";
	// only 107.8=true authorizes replacing the shared upload key. Native
	// DecodeSliceUploadRsp (0x19A6BF8) and OnBodyDataRecvInternal (0x19862B4).
	for _, tc := range []struct {
		name string
		wire string
		key  string
	}{
		{"changed", "2000da0612120577726f6e673a0772656e657765644001", "renewed"},
		{"unchanged", "2000da0612120577726f6e673a0772656e657765644000", "initial"},
		{"flag absent", "2000da0610120577726f6e673a0772656e65776564", "initial"},
		{"field2 only", "2000da0607120577726f6e67", "initial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := hex.DecodeString(tc.wire)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			result, err := upload(context.Background(), Config{SliceSize: 2, Concurrency: 1, RequestTimeout: time.Second},
				File{Reader: bytes.NewReader([]byte("abc")), Size: 3, UUID: "file", UKey: "initial"},
				func(ctx context.Context, body []byte) ([]byte, error) {
					var req pb.ReqBody
					if err := proto.Unmarshal(body, &req); err != nil {
						return nil, err
					}
					wantKey := "initial"
					if calls > 0 {
						wantKey = tc.key
					}
					if got := req.SliceUpload.UKey.Unwrap(); got != wantKey {
						t.Errorf("slice %d key=%q, want %q", calls, got, wantKey)
					}
					calls++
					if calls == 1 {
						return response, nil
					}
					return []byte{0x20, 0}, nil
				})
			if err != nil || calls != 2 || result.UKey != tc.key {
				t.Fatalf("result=%+v calls=%d err=%v", result, calls, err)
			}
		})
	}
}

func TestUploadSlicesAndKeyRenewal(t *testing.T) {
	data := []byte("abcdefghijklmnopqrstuvw") // Six slices, short final slice.
	file := File{
		Reader: bytes.NewReader(data), Size: int64(len(data)), UUID: "file", UKey: "old-key", AppID: 23,
		StorageExtType: 9, StorageExtValue: []byte("opaque"), CumulateSHA1: [][]byte{bytes.Repeat([]byte{1}, 20)},
	}
	cfg := Config{SliceSize: 4, Concurrency: 2, RequestTimeout: time.Second}
	var mu sync.Mutex
	var firstDone, finalSeen bool
	completed := make(map[uint64]bool)
	var active, peak atomic.Int32
	gate := make(chan struct{})
	var gateOnce sync.Once
	post := func(ctx context.Context, raw []byte) ([]byte, error) {
		var req pb.ReqBody
		if err := proto.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		s := req.SliceUpload
		start, end := s.RangeStart.Unwrap(), s.RangeEnd.Unwrap()
		if !bytes.Equal(s.FileRangeData, data[start:end+1]) {
			t.Errorf("wrong range [%d,%d] data %q", start, end, s.FileRangeData)
		}
		digest := sha1.Sum(s.FileRangeData)
		if !bytes.Equal(s.RangeSha1, digest[:]) || req.AppId.Unwrap() != 23 {
			t.Error("incorrect SHA1 or AppId")
		}
		mu.Lock()
		if start == 0 {
			if s.StorageExtType.Unwrap() != 9 || string(s.StorageExtValue) != "opaque" || s.CumulateSha1 == nil {
				t.Error("missing first-slice metadata")
			}
			firstDone = true
		} else {
			if !firstDone || s.UKey.Unwrap() != "new-key" {
				t.Error("first slice / key renewal ordering violated")
			}
			if s.StorageExtType.IsNone() || s.StorageExtType.Unwrap() != 0 || s.StorageExtValue == nil || s.CumulateSha1 != nil {
				t.Error("incorrect later-slice metadata presence")
			}
		}
		if start == 20 {
			finalSeen = true
			if len(completed) != 5 {
				t.Error("final slice was sent before the other slices completed")
			}
		}
		mu.Unlock()
		if start > 0 && start < 20 {
			n := active.Add(1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			if n == 2 {
				gateOnce.Do(func() { close(gate) })
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			active.Add(-1)
		}
		mu.Lock()
		completed[start] = true
		mu.Unlock()
		rsp := &pb.RspBody{UploadId: req.UploadId, ErrorCode: proto.Int32(0)}
		if start == 0 {
			rsp.SliceUpload = &pb.SliceUploadRsp{Field2: "not-a-key", NewUKey: "new-key", UKeyChanged: true}
		}
		return proto.Marshal(rsp)
	}
	result, err := upload(context.Background(), cfg, file, post)
	if err != nil {
		t.Fatal(err)
	}
	if !finalSeen || result.UKey != "new-key" || len(completed) != 6 || peak.Load() != 2 {
		t.Fatalf("incomplete upload: final=%v key=%q slices=%d peak=%d", finalSeen, result.UKey, len(completed), peak.Load())
	}
}

func TestUploadStopsOnErrors(t *testing.T) {
	cfg := Config{SliceSize: 2, Concurrency: 2, RequestTimeout: time.Second}
	file := File{Reader: bytes.NewReader([]byte("abcdef")), Size: 6, UUID: "file", UKey: "key"}
	t.Run("service", func(t *testing.T) {
		calls := 0
		_, err := upload(context.Background(), cfg, file, func(context.Context, []byte) ([]byte, error) {
			calls++
			return proto.Marshal(&pb.RspBody{ErrorCode: proto.Int32(-5503009), Retryable: true, RetryType: 1})
		})
		var serviceErr *ServiceError
		if !errors.As(err, &serviceErr) || serviceErr.Code != -5503009 || calls != 1 {
			t.Fatalf("unexpected result: calls=%d err=%v", calls, err)
		}
	})
	t.Run("empty acknowledgement", func(t *testing.T) {
		_, err := upload(context.Background(), cfg, file, func(context.Context, []byte) ([]byte, error) { return nil, nil })
		if err == nil {
			t.Fatal("empty response was accepted")
		}
	})
	t.Run("short file", func(t *testing.T) {
		short := file
		short.Size = 7
		_, err := upload(context.Background(), cfg, short, func(context.Context, []byte) ([]byte, error) {
			return proto.Marshal(&pb.RspBody{ErrorCode: proto.Int32(0)})
		})
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected short read, got %v", err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := upload(ctx, cfg, file, func(context.Context, []byte) ([]byte, error) {
			t.Error("canceled upload made a request")
			return nil, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	})
}
