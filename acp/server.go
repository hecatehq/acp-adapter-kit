package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	sdk "github.com/coder/acp-go-sdk"
)

// MaxMessageBytes is the stdio frame limit, including its terminating newline.
const MaxMessageBytes = 1024 * 1024

const outboundWriteQueueSize = 16

// RPCError is the kit's JSON-RPC error contract. Handlers can return native Go
// values or already encoded json.RawMessage data independently of the SDK's
// internal error representation.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if data, err := json.Marshal(e); err == nil {
		return string(data)
	}
	return fmt.Sprintf("code %d: %s", e.Code, e.Message)
}

type AdapterInfo struct {
	Name         string
	Title        string
	Version      string
	Capabilities Capabilities
}

type Capabilities struct {
	Images                bool
	EmbeddedContext       bool
	MCPHTTP               bool
	MCPSSE                bool
	LoadSession           bool
	SessionList           bool
	SessionResume         bool
	SessionClose          bool
	SessionDelete         bool
	AdditionalDirectories bool
	Audio                 bool
}

type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Type        string `json:"type,omitempty"`
}

type Server struct {
	protocols              map[uint16]ProtocolFactory
	info                   AdapterInfo
	initialize             any
	initializeHandler      InitializeHandler
	authMethods            []AuthMethod
	authLogout             bool
	methods                map[string]MethodHandler
	concurrent             map[string]bool
	notifications          map[string]NotificationHandler
	sequencedNotifications map[string]SequencedNotificationHandler
	connectionCleanup      []func()
	requestReceived        map[string]func(uint64, json.RawMessage)
}

type Option func(*Server)

type InitializeHandler func(params json.RawMessage) (any, *RPCError)

type MethodHandler func(ctx *MethodContext, params json.RawMessage) (any, *RPCError)

type NotificationHandler func(params json.RawMessage) error

// SequencedNotificationHandler runs at receipt time. It must return promptly
// and must not wait for work dispatched through the ordinary method queue.
type SequencedNotificationHandler func(sequence uint64, params json.RawMessage) error

type MethodContext struct {
	id            json.RawMessage
	version       uint16
	afterResponse []func()
	sequence      uint64
	conn          *connection
	ctx           context.Context
}

// AfterResponse registers a short nonblocking callback to run after this
// method's successful response is written. Use ConnectionContext for work
// scheduled by the callback. Registration belongs to the method handler.
func (c *MethodContext) AfterResponse(fn func()) {
	c.afterResponse = append(c.afterResponse, fn)
}

// RequestID is the exact ID of the incoming request. It scopes any
// request-bound interaction to this connection and handler lifetime.
func (c *MethodContext) RequestID() json.RawMessage { return append(json.RawMessage(nil), c.id...) }

// Sequence is this method's receipt order on the connection. Sequenced
// notifications share the same ordering, independently of handler scheduling.
func (c *MethodContext) Sequence() uint64 {
	if c == nil {
		return 0
	}
	return c.sequence
}

// Context returns the request-scoped context. It is cancelled when the client
// cancels the request, the handler returns, or the peer transport closes.
func (c *MethodContext) Context() context.Context {
	if c == nil || c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// ConnectionContext is cancelled when the peer transport closes. Unlike
// Context, it remains live after the inbound method has returned, so adapter
// work that outlives a single request can still stop promptly when no ACP peer
// remains to receive its result.
func (c *MethodContext) ConnectionContext() context.Context {
	if c == nil || c.conn == nil || c.conn.lifetimeCtx == nil {
		return context.Background()
	}
	return c.conn.lifetimeCtx
}

func (c *MethodContext) Notify(method string, params any) error {
	if c == nil || c.conn == nil {
		return errors.New("method context is not connected")
	}
	return c.conn.write(serverNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (c *MethodContext) Request(method string, params any) (json.RawMessage, *RPCError, error) {
	return c.RequestContext(c.Context(), method, params)
}

// RequestContext sends a request to the connected ACP client and waits for its
// response or for ctx to be cancelled. A cancelled request is abandoned and a
// best-effort $/cancel_request notification is queued for the client without
// delaying cancellation; it is dropped if the bounded writer queue is full. A
// response that arrives later is discarded instead of being retained for a
// future outbound request.
func (c *MethodContext) RequestContext(ctx context.Context, method string, params any) (json.RawMessage, *RPCError, error) {
	if c == nil || c.conn == nil {
		return nil, nil, errors.New("method context is not connected")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if c.version == 2 {
		// Reserve one cancellation queue slot per visible v2 request. Each
		// subsequent write flushes cancelled IDs before publishing a new request.
		select {
		case c.conn.v2Slots <- struct{}{}:
			defer func() { <-c.conn.v2Slots }()
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-c.ConnectionContext().Done():
			return nil, nil, context.Canceled
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
	}
	id, resultCh, err := c.conn.registerRequest()
	if err != nil {
		return nil, nil, err
	}
	if err := c.conn.write(serverRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}); err != nil {
		c.conn.removeRequest(id)
		return nil, nil, err
	}
	select {
	case result := <-resultCh:
		if result.err != nil {
			return nil, nil, result.err
		}
		return append(json.RawMessage(nil), result.result...), result.rpcErr, nil
	case <-ctx.Done():
		c.conn.abandonRequest(id)
		c.conn.tryWrite(serverNotification{
			JSONRPC: "2.0",
			Method:  "$/cancel_request",
			Params:  cancelRequestParams{RequestID: id},
		})
		return nil, nil, ctx.Err()
	}
}

func WithMethod(method string, handler MethodHandler) Option {
	return func(s *Server) {
		s.methods[method] = handler
	}
}

func WithConcurrentMethod(method string, handler MethodHandler) Option {
	return func(s *Server) {
		s.methods[method] = handler
		s.concurrent[method] = true
	}
}

func WithNotification(method string, handler NotificationHandler) Option {
	return func(s *Server) {
		s.notifications[method] = handler
	}
}

// WithSequencedNotification handles a notification immediately with its
// receipt order, allowing cancellation to cover earlier queued requests.
func WithSequencedNotification(method string, handler SequencedNotificationHandler) Option {
	return func(s *Server) { s.sequencedNotifications[method] = handler }
}

// WithRequestReceived observes a non-initialization request before dispatch. The
// callback must return promptly; it receives a private copy of params. This can
// fence work before an ordered close request reaches its handler.
func WithRequestReceived(method string, handler func(uint64, json.RawMessage)) Option {
	return func(s *Server) { s.requestReceived[method] = handler }
}

// WithConnectionCleanup registers cleanup when an implementation is retired or
// its connection ends. At connection end, the lifetime context is cancelled and
// inbound handlers have drained first. Routed implementations are also retired
// after failed initialization or replacement, before any session request runs.
// Cleanup must finish any work that outlived an accepted request.
func WithConnectionCleanup(handler func()) Option {
	return func(s *Server) {
		if handler != nil {
			s.connectionCleanup = append(s.connectionCleanup, handler)
		}
	}
}

func (s *Server) cleanupConnection() {
	for _, handler := range s.connectionCleanup {
		handler()
	}
}

func WithInitializeResult(result any) Option {
	return func(s *Server) {
		s.initialize = result
	}
}

func WithInitializeHandler(handler InitializeHandler) Option {
	return func(s *Server) {
		s.initializeHandler = handler
	}
}

func WithAuthMethods(methods []AuthMethod) Option {
	return func(s *Server) {
		s.authMethods = append([]AuthMethod(nil), methods...)
	}
}

func WithAuthLogout() Option {
	return func(s *Server) {
		s.authLogout = true
	}
}

func NewServer(info AdapterInfo, opts ...Option) *Server {
	server := &Server{
		info:                   info,
		methods:                map[string]MethodHandler{},
		concurrent:             map[string]bool{},
		notifications:          map[string]NotificationHandler{},
		sequencedNotifications: map[string]SequencedNotificationHandler{},
		requestReceived:        map[string]func(uint64, json.RawMessage){},
	}
	for _, opt := range opts {
		opt(server)
	}
	return server
}

func (s *Server) Serve(input io.Reader, output io.Writer) error {
	if input == nil {
		return errors.New("input is required")
	}
	if output == nil {
		return errors.New("output is required")
	}

	selected := s
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	defer func() {
		lifetimeCancel()
		if selected != s {
			selected.cleanupConnection()
		}
		s.cleanupConnection()
	}()
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxMessageBytes)
	conn := &connection{
		scanner:          scanner,
		protocolRouting:  s.protocols != nil,
		encoder:          json.NewEncoder(output),
		bestEffortWrites: make(chan any, outboundWriteQueueSize),
		v2Slots:          make(chan struct{}, outboundWriteQueueSize),
		pending:          map[string]chan clientResponse{},
		queued:           map[string]struct{}{},
		active:           map[string]context.CancelFunc{},
		cancelled:        map[string]struct{}{},
		lifetimeCtx:      lifetimeCtx,
		lifetimeCancel:   lifetimeCancel,
	}
	handlerErr := make(chan error, 1)
	sendHandlerErr := func(err error) {
		if err == nil {
			return
		}
		select {
		case handlerErr <- err:
		default:
		}
	}
	dispatch := func(req request) {
		ctx, finish := conn.beginInboundRequest(req.ID)
		defer finish()
		ctx.sequence = req.sequence
		ctx.version = req.protocolVersion
		if req.ID != nil {
			ctx.id = *req.ID
		}
		reply := req.server.handle(ctx, req)
		if err := conn.write(reply); err != nil {
			sendHandlerErr(err)
		} else if reply.Error == nil {
			for _, fn := range ctx.afterResponse {
				fn()
			}
		}
	}
	methods := newMethodQueue()
	methodsDone := make(chan struct{})
	go func() {
		defer close(methodsDone)
		for {
			req, ok := methods.pop()
			if !ok {
				return
			}
			dispatch(req)
		}
	}()
	var concurrent sync.WaitGroup
	runConcurrent := func(req request) {
		concurrent.Add(1)
		go func() {
			defer concurrent.Done()
			dispatch(req)
		}()
	}
	waitForHandlers := func() error {
		<-methodsDone
		concurrent.Wait()
		select {
		case err := <-handlerErr:
			return err
		default:
			return nil
		}
	}
	shutdown := func(err error) error {
		methods.close()
		conn.finishRequests(err)
		return waitForHandlers()
	}

	var routing *protocolConnection
	if s.protocols != nil {
		routing = &protocolConnection{factories: s.protocols}
	}
	var received uint64
	for {
		msg, ok, err := conn.readMessage()
		if err != nil {
			var parseErr parseMessageError
			if !errors.As(err, &parseErr) {
				_ = shutdown(err)
				return err
			}
			if err := conn.write(errorResponse(nil, -32700, "parse error", parseErr.Err.Error())); err != nil {
				_ = shutdown(err)
				return err
			}
			continue
		}
		if !ok {
			break
		}
		if routing != nil {
			if rpcErr := routing.validateEnvelope(&msg); rpcErr != nil {
				if err := conn.write(response{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr}); err != nil {
					_ = shutdown(err)
					return err
				}
				continue
			}
		}
		if msg.Method != "" || msg.methodPresent {
			received++
		}
		if msg.ID != nil && msg.Method == "" && (routing == nil || !msg.methodPresent) {
			conn.deliverResponse(msg)
			continue
		}
		if msg.Method == "" && (routing == nil || !msg.methodPresent) {
			continue
		}
		if routing != nil {
			if msg.ID != nil && msg.Method == "initialize" {
				req := request{JSONRPC: msg.JSONRPC, ID: msg.ID, Method: msg.Method, Params: msg.Params}
				reply := routing.initialize(req)
				if routing.selected != nil {
					selected = routing.selected
				}
				if err := conn.write(reply); err != nil {
					_ = shutdown(err)
					return err
				}
				continue
			}
			if routing.selected == nil {
				if msg.ID != nil {
					if err := conn.write(errorResponse(msg.ID, -32600, "Invalid request", "connection is not initialized")); err != nil {
						_ = shutdown(err)
						return err
					}
				}
				continue
			}
			if msg.ID != nil {
				routing.used = true
			}
		}
		if msg.ID == nil && msg.Method == "$/cancel_request" {
			conn.cancelInboundRequest(msg.Params)
			continue
		}
		if msg.ID == nil {
			if handler := selected.sequencedNotifications[msg.Method]; handler != nil {
				if err := handler(received, msg.Params); err != nil {
					_ = shutdown(err)
					return err
				}
				continue
			}
			if handler := selected.notifications[msg.Method]; handler != nil {
				if err := handler(msg.Params); err != nil {
					_ = shutdown(err)
					return err
				}
			}
			continue
		}
		req := request{
			server:   selected,
			sequence: received,
			JSONRPC:  msg.JSONRPC,
			ID:       msg.ID,
			Method:   msg.Method,
			Params:   msg.Params,
		}
		if routing != nil {
			req.protocolVersion = routing.version
		}
		if observe := selected.requestReceived[msg.Method]; observe != nil {
			observe(received, append(json.RawMessage(nil), msg.Params...))
		}
		conn.queueInboundRequest(req.ID)
		if selected.concurrent[msg.Method] {
			runConcurrent(req)
			continue
		}
		methods.push(req)
	}
	if err := shutdown(io.EOF); err != nil {
		return err
	}
	return scanner.Err()
}

func (s *Server) handle(ctx *MethodContext, req request) response {
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		return errorResponse(req.ID, -32600, "invalid request", "jsonrpc must be 2.0")
	}

	if req.Method != "initialize" {
		if handler := s.methods[req.Method]; handler != nil {
			result, rpcErr := handler(ctx, req.Params)
			if rpcErr != nil {
				return response{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}
			}
			return resultResponse(req.ID, result)
		}
		if req.protocolVersion >= 2 {
			return errorResponse(req.ID, -32601, "method not found", req.Method)
		}
	}
	switch req.Method {
	case "initialize":
		if s.initializeHandler != nil {
			result, rpcErr := s.initializeHandler(req.Params)
			if rpcErr != nil {
				return response{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}
			}
			return resultResponse(req.ID, result)
		}
		if s.initialize != nil {
			return resultResponse(req.ID, s.initialize)
		}
		return resultResponse(req.ID, initializeResult{
			ProtocolVersion: sdk.ProtocolVersionNumber,
			AgentCapabilities: agentCapabilities{
				LoadSession: s.info.Capabilities.LoadSession,
				PromptCapabilities: promptCapabilities{
					Image:           s.info.Capabilities.Images,
					Audio:           s.info.Capabilities.Audio,
					EmbeddedContext: s.info.Capabilities.EmbeddedContext,
				},
				MCPCapabilities: mcpCapabilities{
					HTTP: s.info.Capabilities.MCPHTTP,
					SSE:  s.info.Capabilities.MCPSSE,
				},
				Auth:                authCapabilitiesFromServer(s),
				SessionCapabilities: sessionCapabilitiesFromInfo(s.info),
			},
			AgentInfo: agentInfo{
				Name:    s.info.Name,
				Title:   s.info.Title,
				Version: s.info.Version,
			},
			AuthMethods: append([]AuthMethod{}, s.authMethods...),
		})
	case "authenticate",
		"document/didChange",
		"document/didClose",
		"document/didFocus",
		"document/didOpen",
		"document/didSave",
		"logout",
		"mcp/message",
		"nes/accept",
		"nes/close",
		"nes/reject",
		"nes/start",
		"nes/suggest",
		"providers/disable",
		"providers/list",
		"providers/set",
		"session/new",
		"session/fork",
		"session/load",
		"session/resume",
		"session/list",
		"session/set_config_option",
		"session/set_mode",
		"session/prompt",
		"session/cancel",
		"session/close",
		"session/delete":
		return errorResponse(req.ID, -32004, "not implemented", fmt.Sprintf("%s is not implemented in this scaffold", req.Method))
	default:
		return errorResponse(req.ID, -32601, "method not found", req.Method)
	}
}

type request struct {
	sequence        uint64
	protocolVersion uint16
	server          *Server
	JSONRPC         string           `json:"jsonrpc,omitempty"`
	ID              *json.RawMessage `json:"id,omitempty"`
	Method          string           `json:"method"`
	Params          json.RawMessage  `json:"params,omitempty"`
}

type message struct {
	methodPresent bool
	raw           json.RawMessage
	JSONRPC       string           `json:"jsonrpc,omitempty"`
	ID            *json.RawMessage `json:"id,omitempty"`
	Method        string           `json:"method,omitempty"`
	Params        json.RawMessage  `json:"params,omitempty"`
	Result        json.RawMessage  `json:"result,omitempty"`
	Error         *RPCError        `json:"error,omitempty"`
}

type serverNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type serverRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  any             `json:"params,omitempty"`
}

type response struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Result  any              `json:"result,omitempty"`
	Error   *RPCError        `json:"error,omitempty"`
}

func resultResponse(id *json.RawMessage, result any) response {
	return response{JSONRPC: "2.0", ID: id, Result: result}
}

func errorResponse(id *json.RawMessage, code int, message string, data any) response {
	return response{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: message, Data: data}}
}

type initializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities agentCapabilities `json:"agentCapabilities"`
	AgentInfo         agentInfo         `json:"agentInfo"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
}

type agentCapabilities struct {
	LoadSession         bool                 `json:"loadSession,omitempty"`
	PromptCapabilities  promptCapabilities   `json:"promptCapabilities"`
	MCPCapabilities     mcpCapabilities      `json:"mcpCapabilities"`
	Auth                *authCapabilities    `json:"auth,omitempty"`
	SessionCapabilities *sessionCapabilities `json:"sessionCapabilities,omitempty"`
}

type authCapabilities struct {
	Logout *emptyObject `json:"logout,omitempty"`
}

type sessionCapabilities struct {
	List                  *emptyObject `json:"list,omitempty"`
	Resume                *emptyObject `json:"resume,omitempty"`
	Close                 *emptyObject `json:"close,omitempty"`
	Delete                *emptyObject `json:"delete,omitempty"`
	AdditionalDirectories *emptyObject `json:"additionalDirectories,omitempty"`
}

type emptyObject struct{}

type promptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

type mcpCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse,omitempty"`
}

type agentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

func authCapabilitiesFromServer(s *Server) *authCapabilities {
	if s == nil || !s.authLogout {
		return nil
	}
	return &authCapabilities{Logout: &emptyObject{}}
}

func sessionCapabilitiesFromInfo(info AdapterInfo) *sessionCapabilities {
	caps := info.Capabilities
	out := &sessionCapabilities{}
	if caps.SessionList {
		out.List = &emptyObject{}
	}
	if caps.SessionResume {
		out.Resume = &emptyObject{}
	}
	if caps.SessionClose {
		out.Close = &emptyObject{}
	}
	if caps.SessionDelete {
		out.Delete = &emptyObject{}
	}
	if caps.AdditionalDirectories {
		out.AdditionalDirectories = &emptyObject{}
	}
	if out.List == nil &&
		out.Resume == nil &&
		out.Close == nil &&
		out.Delete == nil &&
		out.AdditionalDirectories == nil {
		return nil
	}
	return out
}

type connection struct {
	v2Slots          chan struct{}
	protocolRouting  bool
	scanner          *bufio.Scanner
	encoder          *json.Encoder
	writeMu          sync.Mutex
	bestEffortOnce   sync.Once
	bestEffortWrites chan any
	requestMu        sync.Mutex
	nextID           int64
	pending          map[string]chan clientResponse
	queued           map[string]struct{}
	active           map[string]context.CancelFunc
	cancelled        map[string]struct{}
	closed           bool
	closeErr         error
	lifetimeCtx      context.Context
	lifetimeCancel   context.CancelFunc
}

type clientResponse struct {
	result json.RawMessage
	rpcErr *RPCError
	err    error
}

type cancelRequestParams struct {
	RequestID json.RawMessage `json:"requestId"`
}

type methodQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	closed bool
	items  []request
}

func newMethodQueue() *methodQueue {
	q := &methodQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *methodQueue) push(req request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.items = append(q.items, req)
	q.cond.Signal()
}

func (q *methodQueue) pop() (request, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return request{}, false
	}
	req := q.items[0]
	copy(q.items, q.items[1:])
	q.items[len(q.items)-1] = request{}
	q.items = q.items[:len(q.items)-1]
	return req, true
}

func (q *methodQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

func (c *connection) readMessage() (message, bool, error) {
	for c.scanner.Scan() {
		line := c.scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if c.protocolRouting {
			var raw json.RawMessage
			if err := json.Unmarshal(line, &raw); err != nil {
				return message{}, false, parseMessageError{Err: err}
			}
			return message{raw: raw}, true, nil
		}
		var msg message
		if err := json.Unmarshal(line, &msg); err != nil {
			return message{}, false, parseMessageError{Err: err}
		}
		return msg, true, nil
	}
	if err := c.scanner.Err(); err != nil {
		return message{}, false, err
	}
	return message{}, false, nil
}

func (c *connection) write(value any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.initBestEffortWrites()
	for drained := 0; drained < outboundWriteQueueSize; drained++ {
		select {
		case queued := <-c.bestEffortWrites:
			if err := c.encoder.Encode(queued); err != nil {
				return err
			}
		default:
			return c.encoder.Encode(value)
		}
	}
	return c.encoder.Encode(value)
}

func (c *connection) tryWrite(value any) {
	c.initBestEffortWrites()
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	// Once input closes, no peer remains to consume a best-effort notification.
	// Dropping it also prevents shutdown from waiting on an abandoned output.
	if c.closed {
		return
	}
	select {
	case c.bestEffortWrites <- value:
	default:
	}
}

func (c *connection) initBestEffortWrites() {
	c.bestEffortOnce.Do(func() {
		if c.bestEffortWrites == nil {
			c.bestEffortWrites = make(chan any, outboundWriteQueueSize)
		}
	})
}

func (c *connection) registerRequest() (json.RawMessage, <-chan clientResponse, error) {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	c.nextID++
	raw, err := json.Marshal(fmt.Sprintf("server-%d", c.nextID))
	if err != nil {
		panic(err)
	}
	key := string(raw)
	resultCh := make(chan clientResponse, 1)
	if c.closed {
		if c.closeErr != nil {
			return nil, nil, c.closeErr
		}
		return nil, nil, io.EOF
	}
	c.pending[key] = resultCh
	return raw, resultCh, nil
}

func (c *connection) removeRequest(id json.RawMessage) {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	delete(c.pending, string(id))
}

func (c *connection) abandonRequest(id json.RawMessage) {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	delete(c.pending, string(id))
}

func (c *connection) beginInboundRequest(id *json.RawMessage) (*MethodContext, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	if id == nil {
		return &MethodContext{conn: c, ctx: ctx}, cancel
	}
	key := string(*id)
	c.requestMu.Lock()
	delete(c.queued, key)
	closed := c.closed
	if closed {
		delete(c.cancelled, key)
	} else if _, ok := c.cancelled[key]; ok {
		delete(c.cancelled, key)
		cancel()
	} else {
		c.active[key] = cancel
	}
	c.requestMu.Unlock()
	if closed {
		// A queued request can race transport shutdown and begin only after
		// finishRequests has already drained the active set. Do not let that
		// handler outlive the peer.
		cancel()
	}
	return &MethodContext{conn: c, ctx: ctx}, func() {
		c.requestMu.Lock()
		delete(c.active, key)
		delete(c.cancelled, key)
		c.requestMu.Unlock()
		cancel()
	}
}

func (c *connection) queueInboundRequest(id *json.RawMessage) {
	if id == nil {
		return
	}
	c.requestMu.Lock()
	c.queued[string(*id)] = struct{}{}
	c.requestMu.Unlock()
}

func (c *connection) cancelInboundRequest(params json.RawMessage) {
	var req cancelRequestParams
	if err := json.Unmarshal(params, &req); err != nil || len(req.RequestID) == 0 {
		return
	}
	key := string(req.RequestID)
	c.requestMu.Lock()
	cancel := c.active[key]
	if cancel == nil {
		if _, ok := c.queued[key]; ok {
			c.cancelled[key] = struct{}{}
		}
	}
	c.requestMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *connection) deliverResponse(msg message) {
	if msg.ID == nil {
		return
	}
	response := clientResponse{
		result: append(json.RawMessage(nil), msg.Result...),
		rpcErr: msg.Error,
	}
	key := string(*msg.ID)
	c.requestMu.Lock()
	resultCh := c.pending[key]
	if resultCh != nil {
		delete(c.pending, key)
	}
	c.requestMu.Unlock()
	if resultCh != nil {
		resultCh <- response
	}
}

func (c *connection) finishRequests(err error) {
	if err == nil {
		err = io.EOF
	}
	c.requestMu.Lock()
	if c.closed {
		c.requestMu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	lifetimeCancel := c.lifetimeCancel
	pending := c.pending
	c.pending = map[string]chan clientResponse{}
	active := c.active
	c.active = map[string]context.CancelFunc{}
	c.queued = map[string]struct{}{}
	c.cancelled = map[string]struct{}{}
	c.requestMu.Unlock()
	if lifetimeCancel != nil {
		lifetimeCancel()
	}
	for _, cancel := range active {
		cancel()
	}
	for _, resultCh := range pending {
		resultCh <- clientResponse{err: err}
	}
}

type parseMessageError struct {
	Err error
}

func (e parseMessageError) Error() string {
	return e.Err.Error()
}

func (e parseMessageError) Unwrap() error {
	return e.Err
}
