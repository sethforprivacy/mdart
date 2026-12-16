package crypto

import "testing"

func TestIDAndValidation(t *testing.T) {
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if len(id) != 26 || !ValidID(id) {
		t.Fatalf("unexpected generated id %q", id)
	}
	if NormalizeID("  AbC_12-3  ") != "abc_12-3" {
		t.Fatalf("NormalizeID failed")
	}

	valid := []string{"a", "abc123", "my-doc_1", id}
	for _, v := range valid {
		if !ValidID(v) {
			t.Errorf("expected ValidID(%q) = true", v)
		}
	}
	invalid := []string{"", "-bad", "_bad", "a/b", "../etc", "has space", "a;b", "UPPER", string(make([]byte, 65))}
	for _, v := range invalid {
		if ValidID(v) {
			t.Errorf("expected ValidID(%q) = false", v)
		}
	}
}

func TestPasswordAndHMAC(t *testing.T) {
	h, err := HashPassword("s3cret-pass")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !VerifyPassword(h, "s3cret-pass") {
		t.Fatal("VerifyPassword rejected valid password")
	}
	if VerifyPassword(h, "wrong") || VerifyPassword("malformed", "s3cret-pass") {
		t.Fatal("VerifyPassword accepted invalid input")
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatal("HashPassword accepted empty password")
	}

	secret := []byte("0123456789abcdef0123456789abcdef")
	sig := Sign(secret, "hello")
	if !Verify(secret, "hello", sig) {
		t.Fatal("Verify rejected valid signature")
	}
	if Verify(secret, "tampered", sig) || Verify([]byte("other"), "hello", sig) {
		t.Fatal("Verify accepted invalid signature")
	}

	if !EqualSecret("abc", "abc") || EqualSecret("abc", "abcd") || EqualSecret("abc", "abd") {
		t.Fatal("EqualSecret mismatch")
	}
	if Fingerprint("a") == Fingerprint("b") {
		t.Fatal("Fingerprint collision on distinct inputs")
	}
}

func TestMalformedPasswordAndSignatures(t *testing.T) {
	if VerifyPassword("not-base64:also-bad", "pw") {
		t.Error("VerifyPassword accepted malformed base64")
	}
	if VerifyPassword("c2FsdA==:", "pw") {
		t.Error("VerifyPassword accepted malformed hash")
	}
	if Verify([]byte("secret"), "msg", "%%%") {
		t.Error("Verify accepted malformed base64 signature")
	}
}
