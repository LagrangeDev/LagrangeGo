package client

import (
	"bytes"
	"context"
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
