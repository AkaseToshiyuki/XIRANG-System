package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/interactive"
	"golang.org/x/crypto/ssh"
)

type fileChannel struct {
	session *ssh.Session
	input   io.WriteCloser
	replies *bufio.Scanner
}
type fileReply struct {
	Type   string          `json:"type"`
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (s *sshSession) openFiles(grant interactive.AttachAuthorization) (*fileChannel, error) {
	if !domain.ValidInteractiveID(grant.AllocationID) || len(grant.Token) != 64 || strings.ContainsAny(grant.Token, "\r\n") {
		return nil, ErrUnavailable
	}
	ch, err := s.client.NewSession()
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			ch.Close()
		}
	}()
	in, err := ch.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := ch.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = ch.Start("files " + grant.AllocationID); err != nil {
		return nil, err
	}
	if _, err = io.WriteString(in, grant.Token+"\n"); err != nil {
		return nil, err
	}
	ok = true
	reader := bufio.NewScanner(out)
	// File replies contain a base64-encoded download chunk plus its JSON envelope.
	reader.Buffer(make([]byte, 4096), 4*((interactive.MaxDownloadChunk+2)/3)+1024)
	return &fileChannel{ch, in, reader}, nil
}

// File transfers use their own SSH channel and never write to the user's PTY.
// The browser can keep using the shell while a copy or upload is in progress.
func (service *Service) serveFiles(ctx context.Context, t ticket, remote *sshSession, requests <-chan clientFrame, replies chan<- fileReply) {
	var ch *fileChannel
	defer func() {
		if ch != nil {
			ch.session.Close()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-requests:
			response := fileReply{Type: "files", ID: req.ID}
			var err error
			if ch == nil {
				var grant interactive.AttachAuthorization
				grant, err = service.interactive.PrepareAttach(ctx, t.actor, t.jobID)
				if err == nil {
					ch, err = remote.openFiles(grant)
				}
			}
			if err == nil {
				// Compact the request onto a single line. User strings retain
				// JSON escaping and are never interpreted as shell commands.
				var msg bytes.Buffer
				err = json.Compact(&msg, req.Request)
				if err == nil {
					msg.WriteByte('\n')
					_, err = msg.WriteTo(ch.input)
				}
				if err == nil {
					if ch.replies.Scan() && json.Valid(ch.replies.Bytes()) {
						response.Result = append(json.RawMessage(nil), ch.replies.Bytes()...)
					} else {
						err = errors.New("file channel closed")
					}
				}
			}
			if err != nil {
				response.Error = "file_channel_unavailable"
				if ch != nil {
					ch.session.Close()
					ch = nil
				}
			}
			select {
			case replies <- response:
			case <-ctx.Done():
				return
			}
		}
	}
}
