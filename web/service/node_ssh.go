package service

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"

	"golang.org/x/crypto/ssh"
)

// remoteBinPrefix resolves the panel binary on an SSH node. The deployed binary
// lives at /opt/vpn-ui/vpn-ui-amd64 (deploy.sh); the fallbacks only cover a
// renamed or PATH-installed copy, so an SSH link keeps working without asking
// the operator for a path.
const remoteBinPrefix = `BIN=/opt/vpn-ui/vpn-ui-amd64; if [ ! -x "$BIN" ]; then BIN=$(command -v vpn-ui-amd64 2>/dev/null || command -v vpn-ui 2>/dev/null); fi; [ -n "$BIN" ] || BIN=/opt/vpn-ui/vpn-ui-amd64; `

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *NodeService) sshClientConfig(n *model.Node) (*ssh.ClientConfig, error) {
	var auths []ssh.AuthMethod
	if strings.TrimSpace(n.SshPassword) != "" {
		auths = append(auths, ssh.Password(n.SshPassword))
	}
	if strings.TrimSpace(n.SshKey) != "" {
		signer, err := ssh.ParsePrivateKey([]byte(n.SshKey))
		if err != nil {
			return nil, fmt.Errorf("invalid SSH private key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if len(auths) == 0 {
		return nil, errors.New("no SSH password or private key configured for this node")
	}
	user := strings.TrimSpace(n.SshUser)
	if user == "" {
		return nil, errors.New("SSH username is required")
	}
	return &ssh.ClientConfig{
		User: user,
		Auth: auths,
		// A node link is operator-configured by address just like an API node;
		// there is no pre-shared host-key store, so accept the presented key the
		// same way the node API accepts the panel's self-signed TLS certificate.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         6 * time.Second,
	}, nil
}

func (s *NodeService) dialSSH(n *model.Node) (*ssh.Client, error) {
	cfg, err := s.sshClientConfig(n)
	if err != nil {
		return nil, err
	}
	port := n.Port
	if port <= 0 {
		port = 22
	}
	addr := net.JoinHostPort(strings.TrimSpace(n.Address), strconv.Itoa(port))
	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("SSH connect %s: %w", addr, err)
	}
	return client, nil
}

// runSSHCommand runs one command on an open SSH client. stdin is optional; the
// timeout covers the whole command by running it in a goroutine and closing the
// session's channel when the deadline passes.
func (s *NodeService) runSSHCommand(client *ssh.Client, command string, stdin []byte, timeout time.Duration) ([]byte, []byte, error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, nil, err
	}
	defer session.Close()
	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	if stdin != nil {
		session.Stdin = bytes.NewReader(stdin)
	}
	done := make(chan error, 1)
	go func() {
		done <- session.Run(command)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return stdout.Bytes(), stderr.Bytes(), fmt.Errorf("%w: %s", err, msg)
			}
			return stdout.Bytes(), stderr.Bytes(), err
		}
		return stdout.Bytes(), stderr.Bytes(), nil
	case <-timer.C:
		_ = session.Close()
		return stdout.Bytes(), stderr.Bytes(), errors.New("SSH command timed out")
	}
}

// remoteCommand builds `<resolve binary>; <command>` so callers can just pass
// `"$BIN" ctl ...` as the tail.
func remoteCommand(tail string) string {
	return remoteBinPrefix + tail
}
