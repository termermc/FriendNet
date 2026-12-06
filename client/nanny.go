package client

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"friendnet.org/client/cert"
	"friendnet.org/client/direct"
	"friendnet.org/client/event"
	"friendnet.org/client/room"
	"friendnet.org/common"
	"friendnet.org/common/machine"
	v1 "friendnet.org/protocol/pb/clientrpc/v1"
)

var ErrConnNannyClosed = errors.New("conn nanny closed")
var ErrConnNotOpen = errors.New("connection not open")

// ConnState is the state of a connection.
type ConnState string

const (
	ConnStateClosed  ConnState = "closed"
	ConnStateOpening ConnState = "opening"
	ConnStateOpen    ConnState = "open"
)

func (cs ConnState) ToRpcEnum() v1.ServerConnState {
	switch cs {
	case ConnStateClosed:
		return v1.ServerConnState_SERVER_CONN_STATE_CLOSED
	case ConnStateOpening:
		return v1.ServerConnState_SERVER_CONN_STATE_OPENING
	case ConnStateOpen:
		return v1.ServerConnState_SERVER_CONN_STATE_OPEN
	default:
		return v1.ServerConnState_SERVER_CONN_STATE_UNSPECIFIED
	}
}

// ConnNanny watches over a connection and manages reconnections, reporting state, etc.
// It also owns the Logic passed into it, closing it when Close is called.
type ConnNanny struct {
	maxWait time.Duration
	curWait time.Duration

	logger *slog.Logger

	ctx       context.Context
	ctxCancel context.CancelFunc

	// openCh is closed when the connection is currently open.
	// It is replaced with a new channel each time we transition away from open.
	openCh chan struct{}

	mu       sync.RWMutex
	isClosed bool

	certStore         cert.Store
	directMgr         *direct.Manager
	directPartName    string
	eventPublisher    *event.Publisher
	address           string
	creds             room.Credentials
	logic             room.Logic
	connMethodSupport machine.ConnMethodSupport

	shouldReconnect bool
	connOrNil       *room.Conn

	isDaemonRunning bool

	backoffWaker context.CancelFunc

	state ConnState
}

// NewConnNanny creates a new ConnNanny with the specified server address and credentials.
// It automatically starts trying to connect after instantiation.
//
// The directPartitionName value must be unique among open ConnNanny instances that use the same direct.Manager.
// It could be a server UUID, or something else unique to the connection.
// If an open ConnNanny instance has the name "abc" and this function is called with directPartitionName "abc",
// the connection it manages will fail to open.
func NewConnNanny(
	logger *slog.Logger,
	certStore cert.Store,
	connMethodSupport machine.ConnMethodSupport,
	directMgr *direct.Manager,
	directPartitionName string,
	eventPublisher *event.Publisher,
	address string,
	creds room.Credentials,
	logic room.Logic,
) *ConnNanny {
	ctx, ctxCancel := context.WithCancel(context.Background())

	n := &ConnNanny{
		maxWait: 30 * time.Second,
		curWait: 0,

		logger: logger,

		ctx:       ctx,
		ctxCancel: ctxCancel,

		certStore:         certStore,
		directMgr:         directMgr,
		directPartName:    directPartitionName,
		eventPublisher:    eventPublisher,
		address:           address,
		creds:             creds,
		logic:             logic,
		connMethodSupport: connMethodSupport,

		openCh: make(chan struct{}),

		shouldReconnect: true,
		isDaemonRunning: true,

		backoffWaker: func() {},

		state: ConnStateClosed,
	}

	go n.daemon()

	return n
}

// Address returns the server address.
func (n *ConnNanny) Address() string {
	return n.address
}

// Room returns the name of the room the connection is for.
func (n *ConnNanny) Room() common.NormalizedRoomName {
	return n.creds.Room
}

// Username returns the username used to connect to the room.
func (n *ConnNanny) Username() common.NormalizedUsername {
	return n.creds.Username
}

// SetAddress sets the server address.
// It will not interrupt any open connection and will only take effect on the next reconnection.
// It does not persist any changes to any kind of storage, it is only for this ConnNanny instance.
func (n *ConnNanny) SetAddress(address string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.address = address
}

// SetRoom sets the name of the room the connection is for.
// It will not interrupt any open connection and will only take effect on the next reconnection.
// It does not persist any changes to any kind of storage, it is only for this ConnNanny instance.
func (n *ConnNanny) SetRoom(room common.NormalizedRoomName) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.creds.Room = room
}

// SetUsername sets the username used to connect to the room.
// It will not interrupt any open connection and will only take effect on the next reconnection.
// It does not persist any changes to any kind of storage, it is only for this ConnNanny instance.
func (n *ConnNanny) SetUsername(username common.NormalizedUsername) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.creds.Username = username
}

// SetPassword sets the password used to connect to the room.
// It will not interrupt any open connection and will only take effect on the next reconnection.
// It does not persist any changes to any kind of storage, it is only for this ConnNanny instance.
func (n *ConnNanny) SetPassword(password string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.creds.Password = password
}

func (n *ConnNanny) setStateNoLock(state ConnState) {
	n.state = state

	n.eventPublisher.Publish(&v1.Event{
		Type: v1.Event_TYPE_SERVER_CONN_STATE_CHANGE,
		ServerConn: &v1.Event_ServerConnStateChange{
			State: state.ToRpcEnum(),
		},
	})
}

// WaitOpen blocks until the underlying connection is open, ctx is done, or the nanny is closed.
// The returned *room.Conn is a snapshot; it may become unusable at any time due to disconnects.
// Callers should not retain it beyond a short-lived operation.
func (n *ConnNanny) WaitOpen(ctx context.Context) (*room.Conn, error) {
	for {
		n.mu.RLock()
		if !n.isClosed && n.state == ConnStateOpen && n.connOrNil != nil {
			c := n.connOrNil
			n.mu.RUnlock()
			return c, nil
		}

		// Conn was not open yet, snapshot what we need to wait for it.
		openCh := n.openCh
		isClosed := n.isClosed
		n.mu.RUnlock()

		if isClosed {
			return nil, ErrConnNannyClosed
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-n.ctx.Done():
			return nil, ErrConnNannyClosed
		case <-openCh:
			// openCh closed => transitioned to open; loop to grab conn snapshot.
		}
	}
}

// TryDo calls fn with the current connection snapshot if open; otherwise returns ErrConnNotOpen.
func (n *ConnNanny) TryDo(fn func(*room.Conn) error) error {
	n.mu.RLock()
	if n.isClosed {
		n.mu.RUnlock()
		return ErrConnNannyClosed
	}
	if n.state != ConnStateOpen || n.connOrNil == nil {
		n.mu.RUnlock()
		return ErrConnNotOpen
	}
	c := n.connOrNil
	n.mu.RUnlock()

	return fn(c)
}

// Do waits until the connection is open (or ctx done), then calls fn with the current connection snapshot.
// fn is called without holding the nanny lock.
// If you want to return a value, use DoValue.
func (n *ConnNanny) Do(
	ctx context.Context,
	fn func(ctx context.Context, c *room.Conn) error,
) error {
	c, err := n.WaitOpen(ctx)
	if err != nil {
		return err
	}
	return fn(ctx, c)
}

// DoValue is like ConnNanny.Do, but returns a value.
func DoValue[T any](
	n *ConnNanny,
	ctx context.Context,
	fn func(ctx context.Context, c *room.Conn) (T, error),
) (T, error) {
	c, err := n.WaitOpen(ctx)
	if err != nil {
		var empty T
		return empty, err
	}
	return fn(ctx, c)
}

func (n *ConnNanny) daemon() {
	// Panic recovery: tear down state, close the orphaned conn if any, and restart if appropriate.
	defer func() {
		if rec := recover(); rec != nil {
			n.logger.Error("panic in ConnNanny daemon",
				"address", n.address,
				"room", n.creds.Room,
				"username", n.creds.Username.String(),
				"err", rec,
				"stack", string(debug.Stack()),
			)

			n.mu.Lock()
			orphanedConn := n.connOrNil
			n.connOrNil = nil
			n.setStateNoLock(ConnStateClosed)
			n.openCh = make(chan struct{})
			shouldRestart := !n.isClosed && n.shouldReconnect
			n.isDaemonRunning = shouldRestart
			n.mu.Unlock()

			if orphanedConn != nil {
				_ = orphanedConn.Close()
			}

			if shouldRestart {
				go n.daemon()
			}
		}
	}()

	for {
		n.mu.Lock()
		if n.isClosed || !n.shouldReconnect {
			// Return, not doing anything until either Close() or Connect() flips shouldReconnect.
			// We don't have a dedicated "reconnect signal" channel yet; simplest
			// is to just return and let Connect() start a new daemon if desired.
			n.isDaemonRunning = false
			n.mu.Unlock()
			return
		}
		n.setStateNoLock(ConnStateOpening)
		n.mu.Unlock()

		// Connect outside lock; may block.
		conn, err := room.NewConn(
			n.logger,
			n.logic,
			n.connMethodSupport,
			n.certStore,
			n.directMgr,
			n.directPartName,
			n.eventPublisher,
			n.address,
			n.creds,
		)
		if err != nil {
			n.mu.Lock()
			// Suppress log messages if the ConnNanny was closed while trying to connect.
			if !n.isClosed {
				n.logger.Error("failed to create room connection",
					"address", n.address,
					"room", n.creds.Room,
					"username", n.creds.Username.String(),
					"err", err,
				)
			}

			// Connection never opened, so we do not to close or recreate openCh.
			n.setStateNoLock(ConnStateClosed)

			// Back off.
			if n.curWait < n.maxWait {
				n.curWait += time.Second
			} else {
				n.curWait = n.maxWait
			}

			var backoffCtx context.Context
			backoffCtx, n.backoffWaker = context.WithTimeout(n.ctx, n.curWait)
			n.mu.Unlock()

			<-backoffCtx.Done()

			continue
		}

		// Check if a Close or Disconnect happened since the connection opened.
		n.mu.Lock()
		if n.isClosed || !n.shouldReconnect {
			n.mu.Unlock()
			_ = conn.Close()
			// Loop will return next iteration if this condition stays true.
			continue
		}

		// Connection is open!
		// Set connection and state, then signal to waiters that it is open.
		n.connOrNil = conn
		n.setStateNoLock(ConnStateOpen)
		select {
		case <-n.openCh:
		default:
			close(n.openCh)
		}
		n.curWait = 0
		n.mu.Unlock()

		// Wait for connection to end.
		<-conn.Context.Done()

		// Transition away from open: clear conn and reset openCh so WaitOpen blocks again.
		n.mu.Lock()
		if n.connOrNil == conn {
			n.connOrNil = nil
		}
		n.setStateNoLock(ConnStateClosed)
		n.openCh = make(chan struct{})
		n.mu.Unlock()

		// Loop will reconnect if shouldReconnect remains true.
	}
}

// Close closes the ConnNanny, and as a result, the underlying connection.
// If you want to disconnect the underlying connection, use Disconnect.
// Subsequent calls are no-op.
func (n *ConnNanny) Close() error {
	n.mu.Lock()
	if n.isClosed {
		n.mu.Unlock()
		return nil
	}
	n.isClosed = true
	n.shouldReconnect = false
	n.setStateNoLock(ConnStateClosed)

	oldConn := n.connOrNil
	n.connOrNil = nil

	n.ctxCancel()

	n.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}

	_ = n.logic.Close()

	return nil
}

// IsClosed returns whether the ConnNanny itself is closed.
// To check whether the underlying connection is closed, use State.
func (n *ConnNanny) IsClosed() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.isClosed
}

// State returns the underlying connection state.
func (n *ConnNanny) State() ConnState {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.isClosed {
		return ConnStateClosed
	}
	return n.state
}

// Connect schedules a reconnection (if not already connected), and enables automatic reconnection.
// No-op if the ConnNanny is closed.
func (n *ConnNanny) Connect() {
	n.mu.Lock()
	if n.isClosed {
		n.mu.Unlock()
		return
	}
	n.shouldReconnect = true
	n.backoffWaker()

	// If the daemon has exited, start it again.
	// It may still be running (such as if a disconnect was followed by a reconnect quicker than it could observe), in
	// which case we don't want to start a new daemon that would compete with the existing one.
	startDaemon := !n.isDaemonRunning
	n.isDaemonRunning = true
	n.mu.Unlock()

	if startDaemon {
		go n.daemon()
	}
}

// Disconnect closes the current underlying connection and disables reconnection.
// The underlying connection will not be reopened until Connect is called.
// No-op if the ConnNanny is closed.
func (n *ConnNanny) Disconnect() {
	n.mu.Lock()
	if n.isClosed {
		n.mu.Unlock()
		return
	}

	oldConn := n.connOrNil
	n.connOrNil = nil

	n.shouldReconnect = false
	n.setStateNoLock(ConnStateClosed)

	// Ensure WaitOpen blocks until we open again.
	n.openCh = make(chan struct{})

	n.backoffWaker()

	n.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}
}
