package local

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func daemonIdentity(record DaemonRecord) *url.URL {
	return &url.URL{
		Scheme: "urn",
		Opaque: "artel:daemon:v" + strconv.Itoa(record.Version) + ":" + record.DatabaseInstanceID + ":" + strings.TrimPrefix(record.Endpoint, "https://"),
	}
}

// NewDaemonTLS creates a fresh loopback server key for one daemon run. The
// discovery record pins its certificate and carries the database identity.
func NewDaemonTLS(address, databaseID string) (DaemonRecord, *tls.Config, error) {
	record := DaemonRecord{Version: daemonProtocolVersion, Endpoint: "https://" + address, DatabaseInstanceID: databaseID}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return DaemonRecord{}, nil, err
	}
	now := time.Now()
	cert := &x509.Certificate{
		NotBefore:   now.Add(-time.Minute),
		NotAfter:    now.AddDate(100, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		URIs:        []*url.URL{daemonIdentity(record)},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return DaemonRecord{}, nil, err
	}
	sum := sha256.Sum256(der)
	record.CertificateSHA256 = hex.EncodeToString(sum[:])
	if err = record.validate(); err != nil {
		return DaemonRecord{}, nil, err
	}
	config := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	return record, config, nil
}

type daemonTransport struct {
	origin    string
	transport *http.Transport
}

func (t daemonTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != t.origin || req.URL.User != nil || req.URL.Opaque != "" ||
		(req.Host != "" && req.Host != t.origin) {
		return nil, errors.New("request outside the verified daemon endpoint")
	}
	return t.transport.RoundTrip(req)
}

func (t daemonTransport) CloseIdleConnections() { t.transport.CloseIdleConnections() }

// newDaemonClient builds a direct loopback HTTP client pinned to one trusted
// record. Reconnecting always verifies the peer before sending any HTTP data.
func newDaemonClient(record DaemonRecord, endpoint string, headerTimeout time.Duration) (*http.Client, error) {
	if err := record.validate(); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(endpoint, "https://") || endpoint != record.Endpoint {
		return nil, errors.New("endpoint does not match verified daemon discovery; check the address and daemon version")
	}
	host := strings.TrimPrefix(endpoint, "https://")
	expectedIdentity := daemonIdentity(record).String()
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		IdleConnTimeout:       time.Minute,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			// #nosec G402 -- VerifyConnection requires the pinned leaf, database identity and loopback address.
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) != 1 {
					return errors.New("missing daemon certificate")
				}
				leaf := state.PeerCertificates[0]
				sum := sha256.Sum256(leaf.Raw)
				if hex.EncodeToString(sum[:]) != record.CertificateSHA256 {
					return errors.New("daemon certificate no longer matches discovery")
				}
				if len(leaf.URIs) != 1 || leaf.URIs[0].String() != expectedIdentity || leaf.VerifyHostname("127.0.0.1") != nil {
					return errors.New("daemon certificate identity mismatch")
				}
				return nil
			},
		},
	}
	return &http.Client{
		Transport: daemonTransport{origin: host, transport: transport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}
