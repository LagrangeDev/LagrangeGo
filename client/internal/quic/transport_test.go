package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"

	pb "github.com/LagrangeDev/LagrangeGo/client/packets/pb/service/quic"
	"github.com/LagrangeDev/LagrangeGo/internal/proto"
)

func testTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "upload.invalid"},
		DNSNames: []string{"upload.invalid"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}, NextProtos: []string{"h3"}},
		&tls.Config{RootCAs: roots}
}

func serveHTTP3(t *testing.T, handler http.HandlerFunc) Config {
	t.Helper()
	serverTLS, clientTLS := testTLS(t)
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http3.Server{TLSConfig: serverTLS, Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(udp) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = udp.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	return Config{Endpoint: netip.MustParseAddrPort(udp.LocalAddr().String()), Domain: "upload.invalid", TLSConfig: clientTLS}
}

// Use the library's HTTP/3 server so a missing DATA frame is rejected by an
// independent protocol parser, rather than accepted by a matching custom peer.
func TestUploadOverHTTP3(t *testing.T) {
	data := []byte("abcdefghijklmnopqrstuvwxyz")
	var mu sync.Mutex
	received := make(map[uint64][]byte)
	var remoteAddr string
	cfg := serveHTTP3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 3 || r.Host != "upload.invalid" || r.URL.Path != "/sliceupload" || r.Method != http.MethodPost || r.TLS.ServerName != "upload.invalid" {
			t.Errorf("wrong request: %s %s %s %s SNI=%s", r.Proto, r.Method, r.Host, r.URL, r.TLS.ServerName)
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, "body read failed", http.StatusBadRequest)
			return
		}
		if r.ContentLength != int64(len(raw)) || r.Header.Get("X-Retried-Times") != "0" {
			t.Errorf("wrong request headers: %v, length=%d", r.Header, r.ContentLength)
		}
		var req pb.ReqBody
		if err := proto.Unmarshal(raw, &req); err != nil || req.SliceUpload == nil {
			t.Errorf("invalid protobuf: %v", err)
			http.Error(w, "invalid protobuf", http.StatusBadRequest)
			return
		}
		s := req.SliceUpload
		start := s.RangeStart.Unwrap()
		mu.Lock()
		if remoteAddr == "" {
			remoteAddr = r.RemoteAddr
		}
		if remoteAddr != r.RemoteAddr {
			t.Error("upload opened another connection")
		}
		if start == 24 && len(received) != 6 {
			t.Error("final slice did not wait for earlier slices")
		}
		received[start] = s.FileRangeData
		mu.Unlock()
		if start > 0 && s.UKey.Unwrap() != "renewed" {
			t.Error("renewed UKey was not forwarded")
		}
		rsp := &pb.RspBody{UploadId: req.UploadId, ErrorCode: proto.Int32(0)}
		if start == 0 {
			rsp.SliceUpload = &pb.SliceUploadRsp{Field2: "not-a-key", NewUKey: "renewed", UKeyChanged: true}
		}
		payload, err := proto.Marshal(rsp)
		if err != nil {
			t.Error(err)
			http.Error(w, "encode failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	})
	cfg.SliceSize, cfg.Concurrency = 4, 3
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := Upload(ctx, cfg, File{Reader: bytes.NewReader(data), Size: int64(len(data)), UUID: "file", UKey: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	if result.UKey != "renewed" {
		t.Fatalf("wrong final UKey %q", result.UKey)
	}
	mu.Lock()
	defer mu.Unlock()
	var rebuilt []byte
	for start := uint64(0); start < uint64(len(data)); start += 4 {
		rebuilt = append(rebuilt, received[start]...)
	}
	if !bytes.Equal(rebuilt, data) || len(received) != 7 {
		t.Fatalf("wrong uploaded file: %q, slices=%d", rebuilt, len(received))
	}
}

func TestHTTP3ResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"status", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }, "HTTP status 403"},
		{"business error", func(w http.ResponseWriter, r *http.Request) {
			payload, err := proto.Marshal(&pb.RspBody{ErrorCode: proto.Int32(-5503009), ErrorMessage: "invalid upload key"})
			if err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(payload)
		}, "server error -5503009: invalid upload key"},
		{"text error", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "invalid request", http.StatusBadRequest)
		}, "invalid request"},
		{"truncated", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
		}, ""},
		{"oversized", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(make([]byte, maxResponseSize+1))
		}, "response body too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := serveHTTP3(t, tc.handler)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := dial(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.post(ctx, []byte("request")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestUploadHTTP3SliceBoundaries(t *testing.T) {
	for _, size := range []int{DefaultSliceSize - 1, DefaultSliceSize, DefaultSliceSize + 1, 2 * DefaultSliceSize, 2*DefaultSliceSize + 17} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			// Use raw response bytes to keep the simulated server independent
			// of the client's response field names/tags. 107.2 is a decoy;
			// the native renewal uses 107.7 and the flag at 107.8.
			firstResponse, err := hex.DecodeString("2000da0612120577726f6e673a0772656e657765644001")
			if err != nil {
				t.Fatal(err)
			}
			data := make([]byte, size)
			for i := range data {
				data[i] = byte(i*31 + 7)
			}
			var mu sync.Mutex
			received := make(map[uint64]bool)
			cfg := serveHTTP3(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					http.Error(w, "read failed", http.StatusBadRequest)
					return
				}
				var req pb.ReqBody
				if err := proto.Unmarshal(body, &req); err != nil || req.SliceUpload == nil {
					t.Errorf("invalid request protobuf: %v", err)
					http.Error(w, "bad protobuf", http.StatusBadRequest)
					return
				}
				s := req.SliceUpload
				start := s.RangeStart.Unwrap()
				wantKey := "initial"
				if start > 0 {
					wantKey = "renewed"
				}
				if s.UKey.Unwrap() != wantKey {
					http.Error(w, "invalid upload key", http.StatusBadRequest)
					return
				}
				end := min(start+DefaultSliceSize, uint64(size))
				if start >= uint64(size) || s.RangeEnd.Unwrap() != end-1 || !bytes.Equal(s.FileRangeData, data[start:end]) {
					t.Errorf("wrong slice range/data: %d..%d", start, s.RangeEnd.Unwrap())
					http.Error(w, "invalid range", http.StatusBadRequest)
					return
				}
				digest := sha1.Sum(s.FileRangeData)
				if !bytes.Equal(digest[:], s.RangeSha1) {
					t.Error("wrong slice SHA1")
				}
				mu.Lock()
				if received[start] {
					t.Errorf("duplicate slice at %d", start)
				}
				received[start] = true
				mu.Unlock()
				if start == 0 {
					_, _ = w.Write(firstResponse)
				} else {
					_, _ = w.Write([]byte{0x20, 0})
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := Upload(ctx, cfg, File{Reader: bytes.NewReader(data), Size: int64(size), UUID: "file", UKey: "initial"})
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if result.UKey != "renewed" || len(received) != (size-1)/DefaultSliceSize+1 {
				t.Fatalf("result=%+v slices=%d", result, len(received))
			}
		})
	}
}

func TestHTTP3RequestCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reqCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	serverCanceled := make(chan struct{})
	cfg := serveHTTP3(t, func(w http.ResponseWriter, r *http.Request) {
		cancelRequest()
		<-r.Context().Done()
		close(serverCanceled)
	})
	conn, err := dial(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.post(reqCtx, []byte("request")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	select {
	case <-serverCanceled:
	case <-ctx.Done():
		t.Fatal("server did not observe stream cancellation")
	}
}
