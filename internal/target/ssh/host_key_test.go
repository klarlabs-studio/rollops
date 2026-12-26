package ssh

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// hostKeySettings decides whether Rollops will talk to a host it cannot verify, and was
// entirely untested. The design is sound — a pinned key verifies, an explicit opt-in
// skips, and the default refuses rather than trusting on first use — but one path
// undermined it: a pinned key that failed to parse fell through, and combined with a
// stale insecureSkipHostKeyCheck from dev it removed verification altogether. That is the
// one outcome neither setting expresses.

// fakeHostKey is a real parsed public key, used as the key a server presents.
func fakeHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	// A fixed ed25519 authorized_keys line. Deterministic so the test does not depend on
	// key generation.
	const authorized = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEijmr5Ivj1MvUBBGYlHYVWNbEbEBZFhpJgYYcnQoLZL rollops-test"
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorized))
	if err != nil {
		t.Fatalf("parsing the test host key: %v", err)
	}
	return pk
}

func hostKeyCallback(s spec) ssh.HostKeyCallback {
	callback, _ := hostKeySettings(s)
	return callback
}

func addr(t *testing.T) net.Addr {
	t.Helper()
	a, err := net.ResolveTCPAddr("tcp", "10.0.0.1:22")
	if err != nil {
		t.Fatalf("resolving a test address: %v", err)
	}
	return a
}

// The secure default: no pin, no opt-in, so refuse. Trust-on-first-use would accept
// whatever answered, which is the whole attack.
func TestAnUnpinnedHostIsRefused(t *testing.T) {
	err := hostKeyCallback(spec{})("host:22", addr(t), fakeHostKey(t))

	if err == nil {
		t.Fatal("a host with no pinned key was accepted: Rollops would deploy to whatever " +
			"answered on that address")
	}
	if !strings.Contains(err.Error(), "hostKey") {
		t.Errorf("error = %q, want it to name the setting that fixes it", err)
	}
}

// A pinned key that matches the presented key verifies.
func TestAPinnedHostKeyVerifies(t *testing.T) {
	key := fakeHostKey(t)
	pinned := string(ssh.MarshalAuthorizedKey(key))

	if err := hostKeyCallback(spec{"hostKey": pinned})("host:22", addr(t), key); err != nil {
		t.Errorf("the pinned key did not verify the identical presented key: %v", err)
	}
}

// A pinned key that does not match must be refused, or pinning means nothing.
func TestADifferentHostKeyIsRefused(t *testing.T) {
	const otherKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICJ3Hs0kIFOEHzTVEZC7uYbHYUgWEUAqHl0Tvz1cGmDf other"
	pinned, _, _, _, err := ssh.ParseAuthorizedKey([]byte(otherKey))
	if err != nil {
		t.Skipf("second test key unusable: %v", err)
	}

	callbackErr := hostKeyCallback(spec{"hostKey": string(ssh.MarshalAuthorizedKey(pinned))})(
		"host:22", addr(t), fakeHostKey(t))

	if callbackErr == nil {
		t.Fatal("a host presenting a different key than the pin was accepted: the pin would " +
			"be decoration")
	}
}

// The explicit opt-in still works — it exists for throwaway hosts and removing it would
// be a different change.
func TestTheExplicitOptInSkipsVerification(t *testing.T) {
	if err := hostKeyCallback(spec{"insecureSkipHostKeyCheck": true})(
		"host:22", addr(t), fakeHostKey(t)); err != nil {
		t.Errorf("insecureSkipHostKeyCheck did not skip verification: %v", err)
	}
}

// The hole. A pin that does not parse is a configuration error, and it must not fall
// through to the insecure branch: an operator who set hostKey has asked for verification,
// and a typo there combined with a leftover dev flag would silently remove it.
func TestAnUnparseablePinIsRefusedEvenWithTheOptInSet(t *testing.T) {
	err := hostKeyCallback(spec{
		"hostKey":                  "ssh-ed25519 this-is-not-base64-and-never-was",
		"insecureSkipHostKeyCheck": true,
	})("host:22", addr(t), fakeHostKey(t))

	if err == nil {
		t.Fatal("a malformed pin plus a stale insecure opt-in accepted the host unverified. " +
			"An operator who set hostKey asked for verification; a typo must not silently " +
			"remove it, which is the one outcome neither setting expresses.")
	}
	if !strings.Contains(err.Error(), "unparseable") {
		t.Errorf("error = %q, want it to say the pin could not be parsed so the typo is "+
			"findable — 'no pinned host key' would be misleading when one is set", err)
	}
}

// Without the opt-in, a malformed pin must also refuse, and say why.
func TestAnUnparseablePinIsRefusedOnItsOwn(t *testing.T) {
	err := hostKeyCallback(spec{"hostKey": "garbage"})("host:22", addr(t), fakeHostKey(t))

	if err == nil {
		t.Fatal("a malformed pin was accepted")
	}
	if !strings.Contains(err.Error(), "unparseable") {
		t.Errorf("error = %q, want it to name the parse failure", err)
	}
}

func TestDialNegotiatesPinnedHostKey(t *testing.T) {
	_, pinnedKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := ssh.NewSignerFromKey(pinnedKey)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ssh.NewSignerFromKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "client-key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(other)
	server.AddHostKey(pinned)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serverResult := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverResult <- err
			return
		}
		defer func() { _ = conn.Close() }()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			serverResult <- err
			return
		}
		session, _, _, err := ssh.NewServerConn(conn, server)
		serverResult <- err
		if err == nil {
			_ = session.Close()
		}
	}()

	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	transport, err := dialSSH(spec{
		"host": host, "port": port, "privateKeyPath": keyPath,
		"hostKey": string(ssh.MarshalAuthorizedKey(pinned.PublicKey())),
	})
	if err != nil {
		t.Fatalf("dial with pinned key: %v, cause: %v", err, errors.Unwrap(err))
	}
	_ = transport.(*sshTransport).Close()
	if err := <-serverResult; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
}

// #352: an ssh agent with several keys offers them before the one a target
// names, and sshd stops at MaxAuthTries. The target authenticates with the
// key file it is given and nothing else, whatever agent the process can see.
func TestAuthUsesOnlyTheGivenKeyFile(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "agent.sock"))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_test")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	methods, err := authMethods(spec{"privateKeyPath": path})
	if err != nil {
		t.Fatal(err)
	}
	if len(methods) != 1 {
		t.Fatalf("authMethods returned %d methods, want exactly the key file's", len(methods))
	}
}
