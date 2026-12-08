package client

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net/netip"
	"testing"

	"github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/oidb"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
)

func TestPrepareQUICUpload(t *testing.T) {
	upload := &oidb.UploadResp{
		UKey: proto.String("main-key"), Domain: "upload.invalid",
		IPv4S: []*oidb.IPv4{{OutIP: 0x0100007f, OutPort: 8080, InIP: 0x01010101}},
		MsgInfo: &oidb.MsgInfo{MsgInfoBody: []*oidb.MsgInfoBody{
			{Index: &oidb.IndexNode{FileUuid: "main", SubType: 0, AppId: 19}},
			{Index: &oidb.IndexNode{FileUuid: "thumb", SubType: 100, AppId: 20}},
		}},
		SubFileInfos:  []*oidb.SubFileInfo{{SubType: 100, UKey: "thumb-key", IPv6S: []*oidb.IPv6{{OutIP: netip.IPv6Loopback().AsSlice(), OutPort: 80}}}},
		Ext:           []*oidb.RichMediaStorageTransInfo{{SubType: 0, ExtType: 3, ExtValue: []byte("main-ext")}, {SubType: 100, ExtType: 4, ExtValue: []byte("thumb-ext")}},
		UploadControl: &oidb.UploadControl{SliceSize: 8, ConcurrencyCount: 2},
	}
	for _, subtype := range []uint32{0, 100} {
		cfg, file, err := prepareQUICUpload(bytes.NewReader([]byte("data")), 4, upload, subtype)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Endpoint.Port() != 443 || cfg.Domain != "upload.invalid" || cfg.SliceSize != 8 || cfg.Concurrency != 2 {
			t.Fatalf("wrong config: %+v", cfg)
		}
		if subtype == 0 {
			if cfg.Endpoint.Addr() != netip.MustParseAddr("127.0.0.1") || file.UUID != "main" || file.UKey != "main-key" || file.AppID != 19 || string(file.StorageExtValue) != "main-ext" {
				t.Fatalf("wrong original mapping: %+v %+v", cfg, file)
			}
		} else if cfg.Endpoint.Addr() != netip.IPv6Loopback() || file.UUID != "thumb" || file.UKey != "thumb-key" || file.AppID != 20 || string(file.StorageExtValue) != "thumb-ext" {
			t.Fatalf("wrong subfile mapping: %+v %+v", cfg, file)
		}
	}
}

func TestQUICNegotiationHitDoesNotDial(t *testing.T) {
	upload := &oidb.UploadResp{MsgInfo: &oidb.MsgInfo{MsgInfoBody: []*oidb.MsgInfoBody{{Index: &oidb.IndexNode{FileUuid: "existing"}}}}}
	if err := (&QQClient{}).UploadRichMediaQUIC(context.Background(), nil, 0, upload, 0); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareQUICUploadCumulativeSHA1(t *testing.T) {
	// Independently computed native SHA1 state after 1 MiB of ASCII 'a'.
	const firstState = "0a560be70dd43f123a08f3519016b87dfc0a1eb6"
	for _, subtype := range []uint32{0, 100} {
		for _, size := range []int{7, 1 << 20, 1<<20 + 1, 2 << 20} {
			t.Run(fmt.Sprintf("subtype_%d/size_%d", subtype, size), func(t *testing.T) {
				data := bytes.Repeat([]byte{'a'}, size)
				reader := bytes.NewReader(data)
				if _, err := reader.Seek(int64(size/2), io.SeekStart); err != nil {
					t.Fatal(err)
				}
				upload := &oidb.UploadResp{
					UKey: proto.String("key"), Domain: "upload.invalid",
					IPv4S: []*oidb.IPv4{{OutIP: 0x0100007f}},
					MsgInfo: &oidb.MsgInfo{MsgInfoBody: []*oidb.MsgInfoBody{{Index: &oidb.IndexNode{
						FileUuid: "file", SubType: subtype,
						// The cumulative list must come from the local file, even
						// when the response contains unusable SHA1 metadata.
						Info: &oidb.FileInfo{FileSha1: "not-a-sha1"},
					}}}},
					SubFileInfos: []*oidb.SubFileInfo{{
						SubType: 100, UKey: "thumb-key", IPv4S: []*oidb.IPv4{{OutIP: 0x0100007f}},
					}},
					// Hash pieces must stay 1 MiB when upload slices are 2 MiB.
					UploadControl: &oidb.UploadControl{SliceSize: 2 << 20},
				}
				cfg, file, err := prepareQUICUpload(reader, uint64(size), upload, subtype)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.SliceSize != 2<<20 {
					t.Fatalf("upload slice size changed: %d", cfg.SliceSize)
				}
				wantCount := (size + (1 << 20) - 1) / (1 << 20)
				if len(file.CumulateSHA1) != wantCount {
					t.Fatalf("got %d cumulative entries, want %d", len(file.CumulateSHA1), wantCount)
				}
				if wantCount > 1 && hex.EncodeToString(file.CumulateSHA1[0]) != firstState {
					t.Errorf("first internal state: got %x, want %s", file.CumulateSHA1[0], firstState)
				}
				digest := sha1.Sum(data)
				if !bytes.Equal(file.CumulateSHA1[wantCount-1], digest[:]) {
					t.Errorf("last entry must be final file SHA1: got %x, want %x", file.CumulateSHA1[wantCount-1], digest)
				}
				if offset, err := reader.Seek(0, io.SeekCurrent); err != nil || offset != 0 {
					t.Fatalf("reader offset=%d, err=%v", offset, err)
				}
				var tail [1]byte
				if _, err := file.Reader.ReadAt(tail[:], int64(size-1)); err != nil || tail[0] != 'a' {
					t.Fatalf("upload reader failed after hashing: data=%x, err=%v", tail, err)
				}
			})
		}
	}
}
