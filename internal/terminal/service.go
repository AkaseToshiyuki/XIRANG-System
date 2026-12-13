package terminal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/interactive"
)

var ErrUnavailable = errors.New("terminal unavailable")

const (
	terminalTicketTTL       = 30 * time.Second
	terminalIdleTimeout     = 10 * time.Minute
	terminalSessionDuration = 30 * time.Minute
)

type NodeReader interface {
	GetNode(context.Context, string) (domain.Node, error)
}

type AuditWriter interface {
	AppendAuditEvent(context.Context, domain.AuditEvent) error
}

type ticket struct {
	node      domain.Node
	actor     domain.Principal
	expiresAt time.Time
	jobID     string
}

type Service struct {
	nodes       NodeReader
	connector   Connector
	audits      AuditWriter
	mu          sync.Mutex
	tickets     map[string]ticket
	active      map[string]activeSession
	now         func() time.Time
	upgrader    websocket.Upgrader
	interactive *interactive.Controller
	access      *identity.AccessService
}

type activeSession struct {
	management             bool
	tokenID, sourceTokenID string
	reservedJobID          string
	userID                 string
	nodeID                 string
	cancel                 context.CancelFunc
}

func New(nodes NodeReader, connector Connector, audits AuditWriter) (*Service, error) {
	if nodes == nil || connector == nil {
		return nil, ErrUnavailable
	}
	return &Service{
		nodes: nodes, connector: connector, audits: audits, tickets: make(map[string]ticket), active: make(map[string]activeSession), now: time.Now,
		upgrader: websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: sameOrigin},
	}, nil
}

func (service *Service) Issue(ctx context.Context, nodeID string, principals ...domain.Principal) (string, time.Time, error) {
	return service.issue(ctx, nodeID, "", principals...)
}

func (service *Service) SetInteractive(controller *interactive.Controller, access *identity.AccessService) {
	service.interactive = controller
	service.access = access
}

func (service *Service) IssueManaged(ctx context.Context, jobID string, actor domain.Principal) (string, time.Time, error) {
	if service.interactive == nil {
		return "", time.Time{}, ErrUnavailable
	}
	job, err := service.interactive.Owned(ctx, actor, jobID)
	if err != nil {
		return "", time.Time{}, err
	}
	if job.Status.Terminal() || job.Status == domain.JobStatusCanceling {
		return "", time.Time{}, ErrUnavailable
	}
	return service.issue(ctx, job.NodeID, jobID, actor)
}

func (service *Service) issue(ctx context.Context, nodeID, jobID string, principals ...domain.Principal) (string, time.Time, error) {
	node, err := service.nodes.GetNode(ctx, nodeID)
	if err != nil {
		return "", time.Time{}, err
	}
	if !availableNode(node) {
		return "", time.Time{}, ErrUnavailable
	}
	actor := domain.Principal{Subject: "bootstrap-admin", DisplayName: "Bootstrap administrator", Role: "admin", AuthMethod: "bootstrap"}
	if len(principals) > 0 {
		actor = principals[0]
	}
	if jobID == "" && actor.Role != "admin" {
		return "", time.Time{}, identity.ErrForbidden
	}
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", time.Time{}, err
	}
	secret := base64.RawURLEncoding.EncodeToString(buffer)
	expiresAt := service.now().UTC().Add(terminalTicketTTL)
	service.mu.Lock()
	if service.access != nil {
		if err := service.access.CheckTerminalAuthority(ctx, actor, jobID == ""); err != nil {
			service.mu.Unlock()
			return "", time.Time{}, err
		}
	}
	for id, current := range service.tickets {
		if current.expiresAt.Before(service.now()) {
			delete(service.tickets, id)
		}
	}
	if len(service.tickets) >= 256 {
		service.mu.Unlock()
		return "", time.Time{}, ErrUnavailable
	}
	service.tickets[secret] = ticket{node: node, actor: actor, expiresAt: expiresAt, jobID: jobID}
	service.mu.Unlock()
	return secret, expiresAt, nil
}

func availableNode(node domain.Node) bool {
	return node.ID != "" && node.ManagementAddress != "" && node.RemovedAt == nil && node.CertificateRevokedAt == nil &&
		(node.Status == domain.NodeStatusReady || node.Status == domain.NodeStatusCordoned || node.Status == domain.NodeStatusDraining)
}

type clientFrame struct {
	Lane    int             `json:"lane,omitempty"`
	ID      int             `json:"id"`
	Request json.RawMessage `json:"request,omitempty"`
	Type    string          `json:"type"`
	Columns uint32          `json:"columns"`
	Rows    uint32          `json:"rows"`
}

func sendStatus(connection *websocket.Conn, kind, code string) error {
	_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return connection.WriteJSON(map[string]string{"type": kind, "code": code})
}

func (service *Service) Connect(writer http.ResponseWriter, request *http.Request) {
	// Check origin before consuming the one-use ticket.
	if !sameOrigin(request) {
		http.Error(writer, "origin rejected", http.StatusForbidden)
		return
	}
	id, err := terminalID()
	if err != nil {
		http.Error(writer, "terminal unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	secret := request.URL.Query().Get("ticket")
	service.mu.Lock()
	current, ok := service.tickets[secret]
	delete(service.tickets, secret)
	if !ok || !current.expiresAt.After(service.now()) {
		service.mu.Unlock()
		http.Error(writer, "terminal ticket expired", http.StatusUnauthorized)
		return
	}
	if service.access != nil && service.access.CheckTerminalAuthority(ctx, current.actor, current.jobID == "") != nil {
		service.mu.Unlock()
		http.Error(writer, "terminal authorization expired", http.StatusForbidden)
		return
	}
	if !service.reserveSession(id, current, cancel) {
		service.mu.Unlock()
		http.Error(writer, "terminal session limit reached", http.StatusTooManyRequests)
		return
	}
	service.mu.Unlock()
	if !current.actor.CredentialExpiresAt.IsZero() {
		expiry := time.AfterFunc(time.Until(current.actor.CredentialExpiresAt), cancel)
		defer expiry.Stop()
	}
	defer func() { service.mu.Lock(); delete(service.active, id); service.mu.Unlock() }()
	connection, err := service.upgrader.Upgrade(writer, request, nil)
	if err != nil {
		return
	}
	defer connection.Close()
	stopConnection := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stopConnection()
	connection.SetReadLimit(maxTerminalInputFrame)
	_ = connection.SetReadDeadline(time.Now().Add(15 * time.Second))
	// Authenticate inside the WebSocket, never in a URL or a stored ticket.
	var auth struct {
		Credentials
		AccountPassword string `json:"accountPassword"`
	}
	kind, payload, err := connection.ReadMessage()
	if err != nil {
		return
	}
	valid := kind == websocket.TextMessage && len(payload) <= 8192 && json.Unmarshal(payload, &auth) == nil
	clear(payload)
	credentials := auth.Credentials
	if !valid || credentials.Type != "auth" || !validSize(credentials.Columns, credentials.Rows) {
		_ = sendStatus(connection, "error", "invalid_credentials")
		return
	}
	if current.jobID != "" {
		if credentials.Username != "" || credentials.Password != "" || service.access == nil || service.access.VerifyAccountPassword(ctx, current.actor.UserID, auth.AccountPassword) != nil {
			service.audit(ctx, current, "terminal.session.open", "rejected", id, 0, 0, "account_authentication_failed")
			_ = sendStatus(connection, "error", "account_authentication_failed")
			return
		}
	} else if auth.AccountPassword != "" || !validCredentials(credentials) {
		_ = sendStatus(connection, "error", "invalid_credentials")
		return
	}
	auth.AccountPassword = ""
	auth.Credentials = Credentials{}
	_ = connection.SetReadDeadline(time.Now().Add(90 * time.Second))
	connection.SetPongHandler(func(string) error { return connection.SetReadDeadline(time.Now().Add(90 * time.Second)) })
	// Re-read enrollment state so tickets cannot resurrect a removed node.
	node, err := service.nodes.GetNode(ctx, current.node.ID)
	if err != nil || !availableNode(node) {
		_ = sendStatus(connection, "error", "node_unavailable")
		return
	}
	current.node = node
	if current.jobID != "" {
		if service.interactive == nil {
			_ = sendStatus(connection, "error", "allocation_unavailable")
			return
		}
		grant, err := service.interactive.PrepareAttach(ctx, current.actor, current.jobID)
		if err != nil {
			_ = sendStatus(connection, "error", "allocation_unavailable")
			return
		}
		credentials.Managed = &grant
		credentials.Username = grant.Username
		if !validCredentials(credentials) {
			_ = sendStatus(connection, "error", "invalid_credentials")
			return
		}
	}
	type inputFrame struct {
		kind int
		data []byte
	}
	input := make(chan inputFrame, 1)
	go func() {
		for {
			kind, payload, err := connection.ReadMessage()
			if err != nil {
				cancel()
				return
			}
			select {
			case input <- inputFrame{kind: kind, data: payload}:
			case <-ctx.Done():
				return
			}
		}
	}()
	session, err := service.connector.Open(ctx, node, credentials)
	credentials.Password = ""
	if err != nil {
		// Connector errors are fixed codes, not remote output or credential-bearing errors.
		_ = sendStatus(connection, "error", err.Error())
		service.audit(context.Background(), current, "terminal.session.open", "rejected", id, 0, 0, err.Error())
		return
	}
	defer session.Close()
	service.audit(context.Background(), current, "terminal.session.open", "success", id, 0, 0, "")
	var inputBytes, outputBytes uint64
	closeReason := "browser_disconnected"
	defer func() {
		service.audit(context.Background(), current, "terminal.session.close", "success", id, inputBytes, outputBytes, closeReason)
	}()
	const uploadWindow = 8
	var files [2]chan clientFrame
	fileReplies := make(chan fileReply)
	remote, managed := session.(*sshSession)
	if current.jobID != "" && managed && slices.Contains(node.Capabilities, domain.InteractiveFilesCapability) {
		for lane := range files {
			files[lane] = make(chan clientFrame, uploadWindow)
			go service.serveFiles(ctx, current, remote, files[lane], fileReplies)
		}
	}
	_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
	ready := map[string]any{"type": "ready", "code": ""}
	if files[0] != nil {
		ready["fileWindow"] = uploadWindow
		ready["fileLanes"] = len(files)
	}
	if connection.WriteJSON(ready) != nil {
		return
	}
	idle := time.NewTimer(terminalIdleTimeout)
	defer idle.Stop()
	total := time.NewTimer(terminalSessionDuration)
	defer total.Stop()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case frame := <-input:
			if frame.kind == websocket.BinaryMessage {
				inputBytes += uint64(len(frame.data))
				if session.Input(frame.data) != nil {
					closeReason = "connection_lost"
					goto finished
				}
			} else {
				var resize clientFrame
				if json.Unmarshal(frame.data, &resize) != nil {
					closeReason = "invalid_frame"
					goto finished
				}
				if resize.Type == "files" && resize.Lane >= 0 && resize.Lane < len(files) && files[resize.Lane] != nil && resize.ID > 0 && len(resize.Request) > 0 {
					select {
					case files[resize.Lane] <- resize:
					default:
						_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
						if connection.WriteJSON(fileReply{Type: "files", ID: resize.ID, Error: "file_channel_busy"}) != nil {
							goto finished
						}
					}
				} else if resize.Type != "resize" || session.Resize(resize.Columns, resize.Rows) != nil {
					closeReason = "invalid_frame"
					goto finished
				}
			}
			resetTimer(idle, terminalIdleTimeout)
		case reply := <-fileReplies:
			_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if connection.WriteJSON(reply) != nil {
				goto finished
			}
			resetTimer(idle, terminalIdleTimeout)
		case event, open := <-session.Events():
			if !open {
				closeReason = "session_closed"
				goto finished
			}
			switch event.Type {
			case xirangv1.TerminalEventType_TERMINAL_EVENT_TYPE_OUTPUT:
				outputBytes += uint64(len(event.Data))
				_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if connection.WriteMessage(websocket.BinaryMessage, event.Data) != nil {
					goto finished
				}
				resetTimer(idle, terminalIdleTimeout)
			case xirangv1.TerminalEventType_TERMINAL_EVENT_TYPE_CLOSED, xirangv1.TerminalEventType_TERMINAL_EVENT_TYPE_ERROR:
				closeReason = event.Message
				goto finished
			}
		case <-ping.C:
			if connection.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)) != nil {
				goto finished
			}
		case <-idle.C:
			closeReason = "idle_timeout"
			goto finished
		case <-total.C:
			closeReason = "session_timeout"
			goto finished
		case <-ctx.Done():
			goto finished
		}
	}
finished:
	_ = session.Close()
	_ = sendStatus(connection, "closed", closeReason)
}

// Caller holds mu from ticket consumption through session registration.
// Every admitted workload on a multi-terminal node has room for one browser
// connection. Additional attachments and administrator SSH share the pool.
func (service *Service) reserveSession(id string, current ticket, cancel context.CancelFunc) bool {
	userID := current.actor.UserID
	if userID == "" {
		userID = current.actor.Subject
	}
	reserved := current.jobID != "" && slices.Contains(current.node.Capabilities, domain.InteractiveMultiCapability)
	total, perNode, perUser := 0, 0, 0
	for _, s := range service.active {
		if s.reservedJobID != "" {
			if s.reservedJobID == current.jobID {
				reserved = false
			}
			continue
		}
		total++
		if s.nodeID == current.node.ID {
			perNode++
		}
		if s.userID == userID {
			perUser++
		}
	}
	session := activeSession{management: current.jobID == "", tokenID: current.actor.TokenID, sourceTokenID: current.actor.SourceTokenID, userID: userID, nodeID: current.node.ID, cancel: cancel}
	if reserved {
		session.reservedJobID = current.jobID
	} else if total >= maxTerminalSessions || perNode >= maxTerminalSessionsPerNode || perUser >= 4 {
		return false
	}
	service.active[id] = session
	return true
}

// TerminateUsers invalidates unused terminal tickets and closes active PTYs for
// the supplied local user IDs. It returns the number of affected sessions.
func (service *Service) TerminateUsers(userIDs []string) int {
	wanted := make(map[string]struct{}, len(userIDs))
	for _, id := range userIDs {
		wanted[id] = struct{}{}
	}
	return service.terminateMatching(func(user, token, source string, management bool) bool { _, ok := wanted[user]; return ok })
}

func (service *Service) TerminateManagementUser(id string) int {
	return service.terminateMatching(func(user, token, source string, management bool) bool { return management && user == id })
}

func (service *Service) TerminateCredential(id string) int {
	return service.terminateMatching(func(user, token, source string, management bool) bool {
		return id != "" && (token == id || source == id)
	})
}

func (service *Service) terminateMatching(matches func(user, token, source string, management bool) bool) int {
	service.mu.Lock()
	cancels := make([]context.CancelFunc, 0)
	for secret, current := range service.tickets {
		id := current.actor.UserID
		if id == "" {
			id = current.actor.Subject
		}
		if matches(id, current.actor.TokenID, current.actor.SourceTokenID, current.jobID == "") {
			delete(service.tickets, secret)
		}
	}
	for _, current := range service.active {
		if matches(current.userID, current.tokenID, current.sourceTokenID, current.management) {
			cancels = append(cancels, current.cancel)
		}
	}
	service.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

func (service *Service) audit(ctx context.Context, current ticket, action, outcome, sessionID string, inputBytes, outputBytes uint64, reason string) {
	if service.audits == nil {
		return
	}
	id, err := terminalID()
	if err != nil {
		return
	}
	details := map[string]string{
		"sessionId": sessionID, "nodeName": current.node.Name,
		"inputBytes": uintToString(inputBytes), "outputBytes": uintToString(outputBytes),
	}
	if current.jobID != "" {
		details["jobId"] = current.jobID
	}
	if reason != "" {
		details["reason"] = reason
	}
	actorID := current.actor.Subject
	if current.actor.UserID != "" {
		actorID = current.actor.UserID
	}
	_ = service.audits.AppendAuditEvent(ctx, domain.AuditEvent{
		ID: id, ActorType: "user", ActorID: actorID, Action: action,
		TargetKind: "node", TargetID: current.node.ID, Outcome: outcome,
		OccurredAt: service.now().UTC(), Details: details,
	})
}

func resetTimer(timer *time.Timer, duration time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(duration)
}

func uintToString(value uint64) string {
	if value == 0 {
		return "0"
	}
	buffer := make([]byte, 0, 20)
	for value > 0 {
		buffer = append(buffer, byte('0'+value%10))
		value /= 10
	}
	for left, right := 0, len(buffer)-1; left < right; left, right = left+1, right-1 {
		buffer[left], buffer[right] = buffer[right], buffer[left]
	}
	return string(buffer)
}

func sameOrigin(request *http.Request) bool {
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || !strings.EqualFold(parsed.Host, request.Host) {
		return false
	}
	if request.TLS != nil {
		return strings.EqualFold(parsed.Scheme, "https")
	}
	return strings.EqualFold(parsed.Scheme, "http")
}
