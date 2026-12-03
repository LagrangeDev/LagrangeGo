package quic

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	quicgo "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	pb "github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/quic"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
)

const (
	maxHeaderSize   = 64 << 10
	maxResponseSize = 4 << 20
)

type connection struct {
	conn   *http3.ClientConn
	domain string
}

func dial(ctx context.Context, cfg Config) (*connection, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if cfg.TLSConfig != nil {
		tlsCfg = cfg.TLSConfig.Clone()
	}
	tlsCfg.ServerName = cfg.Domain
	tlsCfg.NextProtos = []string{http3.NextProtoH3}
	conn, err := quicgo.DialAddr(ctx, cfg.Endpoint.String(), tlsCfg, &quicgo.Config{
		Versions:             []quicgo.Version{quicgo.Version1},
		HandshakeIdleTimeout: 10 * time.Second,
		MaxIdleTimeout:       time.Minute,
		MaxIncomingStreams:   -1,
	})
	if err != nil {
		return nil, fmt.Errorf("quic upload: dial %s: %w", cfg.Endpoint, err)
	}
	// Bind HTTP/3 to this negotiated endpoint and this single connection.
	// ClientConn handles QPACK, HEADERS/DATA framing and control streams;
	// RoundTrip does not redial or retry requests.
	transport := &http3.Transport{MaxResponseHeaderBytes: maxHeaderSize, DisableCompression: true}
	return &connection{conn: transport.NewClientConn(conn), domain: cfg.Domain}, nil
}

func (c *connection) Close() error {
	return c.conn.CloseWithError(quicgo.ApplicationErrorCode(http3.ErrCodeNoError), "")
}

func (c *connection) post(ctx context.Context, body []byte) ([]byte, error) {
	u := url.URL{Scheme: "https", Host: c.domain, Path: "/sliceupload"}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "LagrangeGo")
	req.Header.Set("X-Retried-Times", "0")
	resp, err := c.conn.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxResponseSize {
		return nil, errors.New("sliceupload response body too large")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != int64(len(payload)) {
		return nil, errors.New("sliceupload response content-length mismatch")
	}
	if resp.StatusCode != http.StatusOK {
		var rsp pb.RspBody
		if err := proto.Unmarshal(payload, &rsp); err == nil && (rsp.ErrorCode.IsSome() || rsp.ErrorMessage != "") {
			return nil, fmt.Errorf("sliceupload HTTP status %d: %w", resp.StatusCode,
				&ServiceError{rsp.ErrorCode.Unwrap(), rsp.ErrorMessage, rsp.Retryable, rsp.RetryType, rsp.RetryGapMs})
		}
		return nil, fmt.Errorf("sliceupload HTTP status %d: body=%q", resp.StatusCode, payload[:min(len(payload), 1024)])
	}
	return payload, nil
}
