// Package quic implements the native IETF QUIC sliceupload protocol.
package quic

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	pb "github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/quic"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
)

const (
	DefaultSliceSize   = 1 << 20
	DefaultConcurrency = 4
)

var nextUploadID atomic.Uint64

// Config keeps the UDP destination separate from the logical TLS/HTTP host.
// There is no transport fallback or automatic endpoint switching.
type Config struct {
	Endpoint       netip.AddrPort
	Domain         string
	SliceSize      uint64
	Concurrency    int
	RequestTimeout time.Duration
	TLSConfig      *tls.Config
	// OnProgress receives the server's raw progress after a successful slice
	// response. Concurrent slices can invoke it concurrently.
	OnProgress func(uploadID, sliceIndex uint64, progress float32)
}

// File contains the negotiated metadata and an immutable source for range reads.
// Upload does not close Reader. CumulateSHA1 is the native list of SHA1 states or
// digests, forwarded unchanged on the first slice.
type File struct {
	Reader          io.ReaderAt
	Size            int64
	UUID            string
	UKey            string
	AppID           uint32 // IndexNode.7 -> ReqBody.2
	StorageExtType  uint32
	StorageExtValue []byte
	CumulateSHA1    [][]byte
}

type Result struct {
	UploadID uint64
	UKey     string
}

// ServiceError preserves the server's retry instructions without retrying the
// request or switching to another transport.
type ServiceError struct {
	Code       int32
	Message    string
	Retryable  bool
	RetryType  uint32
	RetryGapMs uint64
}

func (e *ServiceError) Error() string {
	return fmt.Sprintf("quic upload: server error %d: %s", e.Code, e.Message)
}

// Upload sends slice zero first, bounded concurrent middle slices, then the last
// slice after all previous slices succeeded. Every request uses the same QUIC
// connection and a distinct bidirectional stream. Failure cancels the upload.
func Upload(ctx context.Context, cfg Config, file File) (Result, error) {
	if file.Size <= 0 || file.Reader == nil || file.UUID == "" || file.UKey == "" {
		return Result{}, errors.New("quic upload: reader, positive size, UUID and UKey are required")
	}
	if !cfg.Endpoint.IsValid() || cfg.Domain == "" {
		return Result{}, errors.New("quic upload: endpoint and logical domain are required")
	}
	if cfg.SliceSize == 0 {
		cfg.SliceSize = DefaultSliceSize
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = DefaultConcurrency
	}
	if cfg.Concurrency < 1 || cfg.SliceSize > uint64(^uint(0)>>1) {
		return Result{}, errors.New("quic upload: invalid slice size or concurrency")
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 30 * time.Second
	}
	conn, err := dial(ctx, cfg)
	if err != nil {
		return Result{}, err
	}
	defer conn.Close()
	return upload(ctx, cfg, file, conn.post)
}

// postSlice is shared by the wire transport and the file scheduler.
type postSlice func(context.Context, []byte) ([]byte, error)

func upload(ctx context.Context, cfg Config, file File, post postSlice) (Result, error) {
	uploadID := nextUploadID.Add(1)
	ukey := file.UKey
	var keyMu sync.Mutex
	send := func(ctx context.Context, index uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := index * cfg.SliceSize
		length := min(cfg.SliceSize, uint64(file.Size)-start)
		data := make([]byte, int(length))
		if _, err := io.ReadFull(io.NewSectionReader(file.Reader, int64(start), int64(length)), data); err != nil {
			return fmt.Errorf("quic upload: read slice %d: %w", index, err)
		}
		keyMu.Lock()
		key := ukey
		keyMu.Unlock()
		body, err := encodeSlice(file, uploadID, key, start, data)
		if err != nil {
			return fmt.Errorf("quic upload: encode slice %d: %w", index, err)
		}
		reqCtx, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
		defer cancel()
		payload, err := post(reqCtx, body)
		if err != nil {
			if reqCtx.Err() != nil {
				err = reqCtx.Err()
			}
			return fmt.Errorf("quic upload: slice %d: %w", index, err)
		}
		var rsp pb.RspBody
		if err := proto.Unmarshal(payload, &rsp); err != nil {
			return fmt.Errorf("quic upload: decode slice %d: %w", index, err)
		}
		if rsp.ErrorCode.IsNone() && rsp.SliceUpload == nil {
			return fmt.Errorf("quic upload: slice %d response has no upload result", index)
		}
		if rsp.UploadId.IsSome() && rsp.UploadId.Unwrap() != uploadID {
			return fmt.Errorf("quic upload: slice %d response upload ID mismatch", index)
		}
		if rsp.ErrorCode.Unwrap() != 0 {
			return &ServiceError{rsp.ErrorCode.Unwrap(), rsp.ErrorMessage, rsp.Retryable, rsp.RetryType, rsp.RetryGapMs}
		}
		if rsp.SliceUpload != nil && rsp.SliceUpload.UKeyChanged {
			keyMu.Lock()
			ukey = rsp.SliceUpload.NewUKey
			keyMu.Unlock()
		}
		if rsp.SliceUpload != nil && cfg.OnProgress != nil {
			cfg.OnProgress(uploadID, index, rsp.SliceUpload.Progress)
		}
		return nil
	}
	count := (uint64(file.Size)-1)/cfg.SliceSize + 1
	if err := send(ctx, 0); err != nil {
		return Result{}, err
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(cfg.Concurrency)
	for index := uint64(1); index+1 < count; index++ {
		if groupCtx.Err() != nil {
			break
		}
		group.Go(func() error { return send(groupCtx, index) })
	}
	if err := group.Wait(); err != nil {
		return Result{}, err
	}
	if count > 1 {
		if err := send(ctx, count-1); err != nil {
			return Result{}, err
		}
	}
	return Result{UploadID: uploadID, UKey: ukey}, nil
}

func encodeSlice(file File, uploadID uint64, ukey string, start uint64, data []byte) ([]byte, error) {
	digest := sha1.Sum(data)
	slice := &pb.SliceUploadReq{
		FileUuid:        proto.String(file.UUID),
		UKey:            proto.String(ukey),
		RangeStart:      proto.Uint64(start),
		RangeEnd:        proto.Uint64(start + uint64(len(data)) - 1),
		RangeSha1:       digest[:],
		FileRangeData:   data,
		StorageExtType:  proto.Uint32(0),
		StorageExtValue: []byte{}, // A non-nil slice emits tag101 even when empty.
	}
	if start == 0 {
		slice.StorageExtType = proto.Uint32(file.StorageExtType)
		slice.StorageExtValue = append([]byte{}, file.StorageExtValue...)
		if len(file.CumulateSHA1) != 0 {
			slice.CumulateSha1 = &pb.CumulateSha1{Sha1: file.CumulateSHA1}
		}
	}
	return proto.Marshal(&pb.ReqBody{
		Field1:      proto.Uint32(0),
		AppId:       proto.Uint32(file.AppID),
		UploadId:    proto.Uint64(uploadID),
		SliceUpload: slice,
	})
}
