package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// sshTransport is the real SSH implementation of Transport. File moves use the
// shell (cat > path / cat path) to avoid a hard SFTP dependency — lean by
// default. Credentials come from a private key referenced in the target spec;
// secrets are never stored locally by Rollops (the SecretProvider supplies the
// key material at execution time).
type sshTransport struct {
	client *ssh.Client
}

func dialSSH(s spec) (Transport, error) {
	host := s.str("host")
	port := s.str("port")
	if port == "" {
		port = "22"
	}
	user := s.str("user")
	if user == "" {
		user = "deploy"
	}

	auth, err := authMethods(s)
	if err != nil {
		return nil, err
	}
	callback, algorithms := hostKeySettings(s)
	cfg := &ssh.ClientConfig{
		User:              user,
		Auth:              auth,
		HostKeyCallback:   callback,
		HostKeyAlgorithms: algorithms,
		Timeout:           15 * time.Second,
	}
	addr := net.JoinHostPort(host, port)
	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "SSH connection failed; check the endpoint, authentication and spec.hostKey")
	}
	return &sshTransport{client: client}, nil
}

func authMethods(s spec) ([]ssh.AuthMethod, error) {
	keyPath := s.str("privateKeyPath")
	if keyPath == "" {
		return nil, fmt.Errorf("ssh: spec.privateKeyPath is required (key supplied via SecretProvider)")
	}
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "SSH private key could not be read")
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, targetv1.Failf(targetv1.KindOf(err), "connect", err, "SSH private key could not be parsed")
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
}

func hostKeySettings(s spec) (ssh.HostKeyCallback, []string) {
	// A pinned host key in the spec is the secure path; an explicit
	// insecureSkipHostKeyCheck opt-in exists for throwaway/dev hosts only.
	if fp := s.str("hostKey"); fp != "" {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(fp))
		if err == nil {
			// Negotiate a host key of the pinned type before checking its bytes.
			// RSA public key formats also support SHA-2 signature algorithms.
			switch pk.Type() {
			case ssh.KeyAlgoRSA:
				return ssh.FixedHostKey(pk), []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}
			case ssh.CertAlgoRSAv01:
				return ssh.FixedHostKey(pk), []string{ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSAv01}
			default:
				return ssh.FixedHostKey(pk), []string{pk.Type()}
			}
		}
		// A pin that does not parse is a configuration error, and it must not fall through
		// to the insecure branch below. An operator who set hostKey has asked for
		// verification; combining a typo there with a stale insecureSkipHostKeyCheck from
		// dev would silently remove it altogether, which is the one outcome neither
		// setting expresses. Refused with the parse error, so the typo is findable.
		return func(string, net.Addr, ssh.PublicKey) error {
			return fmt.Errorf("ssh: spec.hostKey is set but unparseable, refusing rather than "+
				"connecting unverified: %w", err)
		}, nil
	}
	if b, _ := s["insecureSkipHostKeyCheck"].(bool); b {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	// Default: refuse unknown hosts rather than trust on first use.
	return func(string, net.Addr, ssh.PublicKey) error {
		return fmt.Errorf("ssh: no pinned host key (set spec.hostKey, or spec.insecureSkipHostKeyCheck for dev)")
	}, nil
}

func (t *sshTransport) Close() error { return t.client.Close() }

func (t *sshTransport) Run(ctx context.Context, cmd string) (int, string, error) {
	var stdout bytes.Buffer
	err := t.runSession(ctx, cmd, nil, &stdout)
	if err == nil {
		return 0, stdout.String(), nil
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return exit.ExitStatus(), stdout.String(), nil
	}
	return -1, "", err
}

func (t *sshTransport) WriteFile(ctx context.Context, path string, content []byte) error {
	if err := t.runSession(ctx, "cat > "+shellQuote(path), bytes.NewReader(content), io.Discard); err != nil {
		return fmt.Errorf("ssh: write payload: %w", err)
	}
	return nil
}

func (t *sshTransport) runSession(ctx context.Context, cmd string, stdin io.Reader, stdout io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Closing this binding's connection also interrupts a blocked session open.
	stop := context.AfterFunc(ctx, func() { _ = t.Close() })
	defer stop()
	sess, err := t.client.NewSession()
	if err == nil {
		defer func() { _ = sess.Close() }()
		sess.Stdin, sess.Stdout = stdin, stdout
		err = sess.Run(cmd)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (t *sshTransport) ReadFile(ctx context.Context, path string) ([]byte, error) {
	code, out, err := t.Run(ctx, readFileCommand(path))
	if err != nil {
		return nil, err
	}
	return readFileResult(code, out)
}

// missingFileExit is the exit status readFileCommand uses for "no such file".
// Every non-zero `cat` used to read as absent, so a permission error or an I/O
// failure made a deployed target look like it had never been deployed.
const missingFileExit = 44

func readFileCommand(path string) string {
	q := shellQuote(path)
	return fmt.Sprintf("if [ -e %s ]; then cat %s; else exit %d; fi", q, q, missingFileExit)
}

func readFileResult(code int, out string) ([]byte, error) {
	switch code {
	case 0:
		return []byte(out), nil
	case missingFileExit:
		return nil, ErrNotFound
	default:
		return nil, fmt.Errorf("ssh: read file: exit status %d", code)
	}
}

// shellQuote wraps a value for safe interpolation into a remote shell command.
//
// The single quotes are not enough on their own: a value containing an apostrophe closes
// the quoting and everything after it is interpreted by the remote shell. So
// "/srv/a'; rm -rf /; echo '" became three commands, of which we intended one.
//
// This previously wrapped without escaping, justified as "paths are operator-controlled
// config, not end-user input". That premise does not hold here. A target spec comes from
// the repository's own config, and Rollops documents a multi-tenant model in which
// exactly that config is untrusted — internal/security/confine.go: "In the documented
// 'one repo per customer' model the repo config is untrusted". The confinement allowlists
// exist because a poisoned repo is an expected input, and a path is as good a place to
// hide a command as a command is.
//
// It is also a plain correctness bug for a trusted operator: /home/o'brien/app is a
// legitimate path that produced a broken command.
//
// The escape is the POSIX idiom — end the quoted run, emit an escaped quote, start a new
// run — which is what every shell accepts and needs no shell-specific handling.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// MatchesFile compares release bytes on the remote host. Only the comparison
// status returns over SSH, even when the file is larger than the artifact.
func (t *sshTransport) MatchesFile(ctx context.Context, path string, expected []byte) (bool, error) {
	file := shellQuote(path)
	cmd := fmt.Sprintf("if [ ! -e %s ]; then exit %d; fi; [ -f %s ] || exit 2; cmp -s -- %s -", file, missingFileExit, file, file)
	err := t.runSession(ctx, cmd, bytes.NewReader(expected), io.Discard)
	if err == nil {
		return true, nil
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitStatus() {
		case 1:
			return false, nil
		case missingFileExit:
			return false, ErrNotFound
		}
	}
	return false, err
}
