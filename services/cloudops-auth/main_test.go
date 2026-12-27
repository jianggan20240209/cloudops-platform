package main

import (
	"strings"
	"testing"
	"time"
)

func TestSignAndVerify_RoundTrip(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, err := s.sign("alice", "developer", []string{"cloudops-dev"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	c, err := s.verify(tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Sub != "alice" || c.Role != "developer" {
		t.Fatalf("claims mismatch: %+v", c)
	}
	if len(c.NSS) != 1 || c.NSS[0] != "cloudops-dev" {
		t.Fatalf("namespaces mismatch: %v", c.NSS)
	}
}

func TestVerify_BadSignature(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(time.Hour))
	parts := strings.Split(tok, ".")
	tampered := parts[0] + "." + "AAAA" + parts[1][4:]
	if _, err := s.verify(tampered); err == nil {
		t.Fatal("tampered signature must fail")
	}
}

func TestVerify_Expired(t *testing.T) {
	s := &server{secret: []byte("test-secret"), issuer: "cloudops", ttl: time.Hour}
	tok, _ := s.sign("alice", "viewer", nil, time.Now().Add(-time.Minute))
	if _, err := s.verify(tok); err == nil {
		t.Fatal("expired token must fail")
	}
}

func TestVerify_EmptyAndMalformed(t *testing.T) {
	s := &server{secret: []byte("x"), issuer: "i", ttl: time.Hour}
	for _, in := range []string{"", "abc", "a.b.c", "!!!"} {
		if _, err := s.verify(in); err == nil {
			t.Errorf("verify(%q) should fail", in)
		}
	}
}

func TestVerify_SecretMismatch(t *testing.T) {
	a := &server{secret: []byte("secret-a"), issuer: "i", ttl: time.Hour}
	b := &server{secret: []byte("secret-b"), issuer: "i", ttl: time.Hour}
	tok, _ := a.sign("u", "admin", nil, time.Now().Add(time.Hour))
	if _, err := b.verify(tok); err == nil {
		t.Fatal("token signed with another secret must fail")
	}
}

func TestVerify_StripsBearerPrefix(t *testing.T) {
	s := &server{secret: []byte("k"), issuer: "i", ttl: time.Hour}
	tok, _ := s.sign("u", "viewer", nil, time.Now().Add(time.Hour))
	if _, err := s.verify("Bearer " + tok); err != nil {
		t.Fatalf("should accept Bearer prefix: %v", err)
	}
}

func TestAllow_NamespaceBoundary(t *testing.T) {
	// 限定在 cloudops-dev 的 developer 不能读 monitoring
	if ok, _ := allow("developer", []string{"cloudops-dev"}, "read:pods", "monitoring"); ok {
		t.Fatal("namespace boundary must block")
	}
	if ok, _ := allow("developer", []string{"cloudops-dev"}, "read:pods", "cloudops-dev"); !ok {
		t.Fatal("namespace boundary must allow same ns")
	}
	// 不限定命名空间（nss 为空）时不受边界约束
	if ok, _ := allow("viewer", nil, "read:pods", "monitoring"); !ok {
		t.Fatal("empty namespace list should not restrict")
	}
}

func TestAllow_Wildcards(t *testing.T) {
	if ok, _ := allow("admin", nil, "admin:anything", ""); !ok {
		t.Fatal("admin:* must match")
	}
	if ok, _ := allow("operator", nil, "read:whatever", ""); !ok {
		t.Fatal("read:* must match")
	}
	if ok, _ := allow("viewer", nil, "write:pods", ""); ok {
		t.Fatal("viewer must not write")
	}
	if ok, _ := allow("ghost", nil, "read:pods", ""); ok {
		t.Fatal("unknown role must be denied")
	}
}

func TestSha256Hex_Deterministic(t *testing.T) {
	if sha256Hex("abc") != sha256Hex("abc") {
		t.Fatal("hash must be deterministic")
	}
	if sha256Hex("abc") == sha256Hex("abd") {
		t.Fatal("different input must differ")
	}
	// known value: sha256("abc")
	if got := sha256Hex("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("unexpected sha256: %s", got)
	}
}
