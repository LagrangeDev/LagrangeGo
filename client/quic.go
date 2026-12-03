package client

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"sync"

	richquic "github.com/LagrangeDev/LagrangeGo/client/internal/quic"
	"github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/oidb"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
	"github.com/LagrangeDev/LagrangeGo/utils/binary"
)

// UploadRichMediaQUIC uploads the original file (subtype 0) or a negotiated
// subfile using IETF QUIC v1 only. The caller owns stream and must close it.
// A successful upload updates the response's UKey if the server renewed it.
func (c *QQClient) UploadRichMediaQUIC(ctx context.Context, stream io.ReadSeeker, fileSize uint64, upload *oidb.UploadResp, subtype uint32) error {
	cfg, file, err := prepareQUICUpload(stream, fileSize, upload, subtype)
	if err != nil {
		return err
	}
	if file.UKey == "" { // The negotiation already confirmed the file exists.
		return nil
	}
	if cfg.SliceSize == 0 {
		cfg.SliceSize = richquic.DefaultSliceSize
	}
	c.info("quic upload: domain=%q, endpoint=%s, slice_size=%d bytes", cfg.Domain, cfg.Endpoint, cfg.SliceSize)
	cfg.OnProgress = func(uploadID, sliceIndex uint64, progress float32) {
		c.info("quic upload: upload_id=%d, slice=%d, progress=%g", uploadID, sliceIndex, progress)
	}
	result, err := richquic.Upload(ctx, cfg, file)
	if err != nil {
		return err
	}
	if subtype == 0 {
		upload.UKey = proto.String(result.UKey)
	} else {
		for _, sub := range upload.SubFileInfos {
			if sub.SubType == subtype {
				sub.UKey = result.UKey
				break
			}
		}
	}
	return nil
}

func prepareQUICUpload(stream io.ReadSeeker, fileSize uint64, upload *oidb.UploadResp, subtype uint32) (richquic.Config, richquic.File, error) {
	var cfg richquic.Config
	var file richquic.File
	if upload == nil || upload.MsgInfo == nil {
		return cfg, file, errors.New("quic upload: negotiation has no MsgInfo")
	}
	var index *oidb.IndexNode
	for _, body := range upload.MsgInfo.MsgInfoBody {
		if body != nil && body.Index != nil && body.Index.SubType == subtype {
			index = body.Index
			break
		}
	}
	if index == nil || index.FileUuid == "" {
		return cfg, file, fmt.Errorf("quic upload: missing index for subtype %d", subtype)
	}
	file.UUID, file.AppID = index.FileUuid, index.AppId
	ipv4, ipv6 := upload.IPv4S, upload.IPv6S
	if subtype == 0 {
		file.UKey = upload.UKey.Unwrap()
	} else {
		found := false
		for _, sub := range upload.SubFileInfos {
			if sub != nil && sub.SubType == subtype {
				file.UKey = sub.UKey
				ipv4, ipv6 = sub.IPv4S, sub.IPv6S
				found = true
				break
			}
		}
		if !found {
			return cfg, file, fmt.Errorf("quic upload: missing subfile %d", subtype)
		}
	}
	if file.UKey == "" {
		return cfg, file, nil
	}
	if stream == nil || fileSize == 0 || fileSize > math.MaxInt64 {
		return cfg, file, errors.New("quic upload: reader and positive int64 file size are required")
	}
	file.Reader = &seekerReaderAt{reader: stream}
	file.Size = int64(fileSize)
	for _, ext := range upload.Ext {
		if ext != nil && ext.SubType == subtype {
			file.StorageExtType, file.StorageExtValue = ext.ExtType, ext.ExtValue
			break
		}
	}
	if index.Info != nil && index.Info.FileSha1 != "" {
		hash, err := hex.DecodeString(index.Info.FileSha1)
		if err != nil || len(hash) != 20 {
			return cfg, file, errors.New("quic upload: invalid negotiated file SHA1")
		}
		file.CumulateSHA1 = [][]byte{hash}
	}
	cfg.Domain = upload.Domain
	var addr netip.Addr
	switch {
	case len(ipv4) > 0:
		var err error
		addr, err = netip.ParseAddr(binary.UInt32ToIPV4Address(ipv4[0].OutIP))
		if err != nil {
			return cfg, file, fmt.Errorf("quic upload: invalid IPv4: %w", err)
		}
	case len(ipv6) > 0:
		var ok bool
		addr, ok = netip.AddrFromSlice(ipv6[0].OutIP)
		if !ok || !addr.Is6() {
			return cfg, file, errors.New("quic upload: invalid IPv6")
		}
	default:
		return cfg, file, errors.New("quic upload: negotiation has no upload IP")
	}
	cfg.Endpoint = netip.AddrPortFrom(addr, 443)
	if control := upload.UploadControl; control != nil {
		cfg.SliceSize = control.SliceSize
		cfg.Concurrency = int(control.ConcurrencyCount)
	}
	return cfg, file, nil
}

// A shared ReadSeeker needs serialized Seek/Read pairs when slices run in
// parallel. It is never consumed concurrently through the underlying cursor.
type seekerReaderAt struct {
	mu     sync.Mutex
	reader io.ReadSeeker
}

func (r *seekerReaderAt) ReadAt(p []byte, offset int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.reader.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(r.reader, p)
}
