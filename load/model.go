package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// answerTime is how long the stand-in thinks. It is an assumption about a small
// hosted model, not a measurement of one.
const answerTime = 2 * time.Second

// The quote is in the log that cluster/setup.sh gives every container; the
// operator drops an answer whose quote it cannot find.
const answer = `{"choices":[{"finish_reason":"stop","message":{"content":` +
	`"{\"root_cause\":\"app_exits_error\",\"summary\":\"The database refuses connections.\",\"next_check\":\"Check the database.\",\"quotes\":[\"connect: connection refused\"]}"}}],` +
	`"usage":{"prompt_tokens":1500,"completion_tokens":60}}`

// startModel serves a stand-in for a hosted model on this machine, and gives the
// operator a key for it and the certificate to trust.
func (l *lab) startModel(ctx context.Context, namespace string) (*httptest.Server, error) {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "kind", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
	if err != nil {
		return nil, fmt.Errorf("finding this machine's address in the kind network: %w", err)
	}
	var address net.IP
	for _, field := range strings.Fields(string(out)) {
		if ip := net.ParseIP(field); ip != nil && ip.To4() != nil {
			address = ip
		}
	}
	if address == nil {
		return nil, fmt.Errorf("the kind network has no IPv4 gateway: %q", out)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{address}, IsCA: true, BasicConstraintsValid: true,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	trust := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: namespace},
		Data: map[string]string{"ca.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}))}}
	if err := l.client.Create(ctx, trust); err != nil {
		return nil, err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "dashscope-api", Namespace: namespace}, StringData: map[string]string{"api-key": "not-a-real-key"}}
	if err := l.client.Create(ctx, secret); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(address.String(), "0"))
	if err != nil {
		return nil, err
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(answerTime)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: key}}}
	server.StartTLS()
	return server, nil
}
