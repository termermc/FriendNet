package room

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"friendnet.org/client/cert"
	"friendnet.org/client/direct"
	"friendnet.org/client/event"
	"friendnet.org/common"
	"friendnet.org/common/machine"
	"friendnet.org/protocol"
	pb "friendnet.org/protocol/pb/v1"
	"friendnet.org/stun"
	"github.com/quic-go/quic-go"
	"google.golang.org/protobuf/proto"
)

// ServerPingInterval is the interval between pings sent to the server (and direct connections).
const ServerPingInterval = 10 * time.Second

// ErrRoomConnClosed is returned when trying to interact with a closed room connection.
var ErrRoomConnClosed = errors.New("room connection closed")

// Credentials are the credentials used to authenticate with a room.
type Credentials struct {
	// The room name.
	Room common.NormalizedRoomName

	// The room user's username.
	Username common.NormalizedUsername

	// The room user's password.
	Password string
}

// Arbitrary size to prevent lockups on the incoming bidi channel.
const incomingBidiChanSize = 64

// PingStats are direct connection ping statistics.
type PingStats struct {
	LastPing time.Time
	Rtt      time.Duration
}

// DirectConnEntry is a direct connection to a peer.
// It stores the connection and the last ping round trip time.
// It also stores the last ping timestamp. When sorting connections, we can downrank connections
// whose last ping time is longer from the current time than the ping interval we use. That can
// help avoid dying or congested connections.
type DirectConnEntry struct {
	Conn protocol.ProtoConn

	statsMu sync.Mutex
	stats   PingStats
}

func (e *DirectConnEntry) GetPingStats() PingStats {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	return e.stats
}
func (e *DirectConnEntry) SetPingStats(stats PingStats) {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	e.stats = stats
}

// Conn represents a room connection.
// The room connection contains a connection to a central server, as well as potentially direct connections with peers in the room.
// A Conn is always in an authenticated and usable state until it is closed, either by calling RoomConn.Close, or the connection being interrupted.
//
// Important: Does not close the Logic passed to it.
// The lifecycle of its Logic must be managed at a higher level.
// The reason for this is avoiding reinstantiating Logic on reconnects.
type Conn struct {
	mu       sync.RWMutex
	isClosed bool

	logger *slog.Logger

	logic             Logic
	connMethodSupport machine.ConnMethodSupport

	clientVer *pb.ProtoVersion
	serverVer *pb.ProtoVersion

	// The room name.
	RoomName common.NormalizedRoomName

	// The current user's username.
	Username common.NormalizedUsername

	// The room's context.
	// Done when the connection is closed.
	Context   context.Context
	ctxCancel context.CancelFunc

	serverConn   protocol.ProtoConn
	incomingBidi chan C2cBidi

	// The direct server manager.
	directMgr *direct.Manager

	// The direct connect server partition.
	directPart *direct.Partition

	// A set of usernames that we are currently attempting a direct connection on.
	pendingDirectConns map[common.NormalizedUsername]struct{}

	// Direct connections to room clients.
	// The connections could have been outgoing or incoming,
	// but they are treated the same once established.
	// The key is the client username, the value is a list of connections.
	// The connections can be sorted as needed when accessing.
	directConns map[common.NormalizedUsername][]*DirectConnEntry

	// A cache of direct connect methods for room clients.
	// If no methods are available for a client, the slice will be empty.
	// If we have not checked methods for a client yet, there will be no value for that client.
	// Cleared periodically.
	directPeerMethods map[common.NormalizedUsername][]*pb.ConnMethod

	// A map of direct connect methods for the client.
	// The key is the method ID.
	// They may be verified by the server, they may not.
	directSelfMethods map[string]*pb.ConnMethod

	// A set of usernames that we have failed to directly connect to.
	// Cleared periodically.
	directConnectOutgoingFailures map[common.NormalizedUsername]struct{}

	// A set of usernames that failed to directly connect to us when we sent them CONNECT_TO_ME.
	// Cleared periodically.
	directConnectToMeFailures map[common.NormalizedUsername]struct{}

	// The timeout for establishing outgoing direct connections.
	directOutgoingTimeout time.Duration

	// The interval at which direct connection-related caches are cleared.
	directGcInterval time.Duration

	eventPublisher *event.Publisher
}

// negotiateVersion negotiates the protocol version with the server.
// Returns the server's protocol version if successful.
// Returns a protocol.VersionRejectedError if the server rejected the client's version.
func negotiateVersion(serverConn protocol.ProtoConn, clientVer *pb.ProtoVersion) (*pb.ProtoVersion, error) {
	res, err := serverConn.SendAndReceive(pb.MsgType_MSG_TYPE_VERSION, &pb.MsgVersion{
		Version: clientVer,
	})
	if err != nil {
		return nil, err
	}

	switch payload := res.Payload.(type) {
	case *pb.MsgVersionAccepted:
		return payload.Version, nil
	case *pb.MsgVersionRejected:
		return nil, protocol.VersionRejectedError{
			Reason:  payload.Reason,
			Message: common.StrPtrOr(payload.Message, ""),
		}
	default:
		return nil, protocol.NewUnexpectedMsgTypeError(pb.MsgType_MSG_TYPE_VERSION_ACCEPTED, res.Type, res.Payload)
	}
}

// authenticate authenticates with the server.
// Returns a protocol.AuthRejectedError if the server rejected the request.
func authenticate(serverConn protocol.ProtoConn, creds Credentials) error {
	res, err := serverConn.SendAndReceive(pb.MsgType_MSG_TYPE_AUTHENTICATE, &pb.MsgAuthenticate{
		Room:     creds.Room.String(),
		Username: creds.Username.String(),
		Password: creds.Password,
	})
	if err != nil {
		return err
	}

	switch payload := res.Payload.(type) {
	case *pb.MsgAuthAccepted:
		return nil
	case *pb.MsgAuthRejected:
		return protocol.AuthRejectedError{
			Reason:  payload.Reason,
			Message: common.StrPtrOr(payload.Message, ""),
		}
	default:
		return protocol.NewUnexpectedMsgTypeError(pb.MsgType_MSG_TYPE_AUTH_ACCEPTED, res.Type, res.Payload)
	}
}

// NewConn establishes a room connection.
// If the server rejects the client's protocol version, returns a protocol.VersionRejectedError.
// If the server rejects the client's credentials, returns a protocol.AuthRejectedError.
//
// The directPartitionName value must be unique among open Conn instances that use the same direct.Manager.
// It could be a server UUID, or something else unique to the connection.
// If an open Conn instance has the name "abc" and this function is called with directPartitionName "abc", it will return an error.
func NewConn(
	logger *slog.Logger,
	logic Logic,
	connMethodSupport machine.ConnMethodSupport,
	certStore cert.Store,
	directMgr *direct.Manager,
	directPartitionName string,
	eventPublisher *event.Publisher,
	address string,
	creds Credentials,
) (*Conn, error) {
	clientVer := protocol.CurrentProtocolVersion

	ctx, ctxCancel := context.WithCancel(context.Background())
	conn, err := ConnectWithCertStore(ctx, certStore, address)
	if err != nil {
		ctxCancel()
		return nil, err
	}

	// If setup fails, this function cleans up the connection and context.
	fail := func(err error) (*Conn, error) {
		_ = conn.CloseWithReason("connection setup failed")
		ctxCancel()
		return nil, err
	}

	serverVer, err := negotiateVersion(conn, clientVer)
	if err != nil {
		return fail(err)
	}
	err = authenticate(conn, creds)
	if err != nil {
		return fail(err)
	}

	directPart, err := directMgr.CreatePartition(directPartitionName)
	if err != nil {
		return fail(err)
	}

	c := &Conn{
		logger: logger,

		logic:             logic,
		connMethodSupport: connMethodSupport,

		clientVer: clientVer,
		serverVer: serverVer,

		RoomName: creds.Room,
		Username: creds.Username,

		Context:   ctx,
		ctxCancel: ctxCancel,

		serverConn:   conn,
		incomingBidi: make(chan C2cBidi, incomingBidiChanSize),

		directMgr:                     directMgr,
		directPart:                    directPart,
		pendingDirectConns:            make(map[common.NormalizedUsername]struct{}),
		directConns:                   make(map[common.NormalizedUsername][]*DirectConnEntry),
		directPeerMethods:             make(map[common.NormalizedUsername][]*pb.ConnMethod),
		directSelfMethods:             make(map[string]*pb.ConnMethod),
		directConnectOutgoingFailures: make(map[common.NormalizedUsername]struct{}),
		directConnectToMeFailures:     make(map[common.NormalizedUsername]struct{}),
		directOutgoingTimeout:         10 * time.Second,
		directGcInterval:              5 * time.Minute,

		eventPublisher: eventPublisher,
	}

	go c.directCacheGc()

	go c.c2cLoop()

	go func() {
		c.s2cLoop()

		// S2C loop exited, so the server must have gone away.
		// Close connection.
		_ = c.Close()
	}()
	go func() {
		c.pingLoop()

		// Ping loop exited, so the server must have gone away.
		// Close connection.
		_ = c.Close()
	}()

	go c.runDirectAdsAndLoop()

	return c, nil
}

// Ping sends a ping request to the client and returns the round-trip time.
func (c *Conn) Ping() (time.Duration, error) {
	start := time.Now()
	_, err := c.serverConn.SendAndReceive(pb.MsgType_MSG_TYPE_PING, &pb.MsgPing{
		SentTs: start.UnixMilli(),
	})
	if err != nil {
		return 0, fmt.Errorf("failed to send ping to server: %w", err)
	}

	return time.Since(start), nil
}

// ChangeAccountPassword changes the password on the account the connection is using.
func (c *Conn) ChangeAccountPassword(currentPassword string, newPassword string) error {
	err := c.serverConn.SendAndReceiveAck(pb.MsgType_MSG_TYPE_CHANGE_ACCOUNT_PASSWORD, &pb.MsgChangeAccountPassword{
		CurrentPassword: currentPassword,
		NewPassword:     newPassword,
	})
	if err != nil {
		return fmt.Errorf("failed to change account password: %w", err)
	}

	return err
}

func (c *Conn) pingLoop() {
	ticker := time.NewTicker(ServerPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.Context.Done():
			return
		case <-ticker.C:
			if _, err := c.Ping(); err != nil {
				if protocol.IsErrorConnCloseOrCancel(err) {
					return
				}

				c.logger.Error("failed to ping server",
					"service", "room.Conn",
					"err", err,
				)
			}
		}
	}
}

// Close closes the room connection.
// Subsequent calls are no-op.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return nil
	}
	c.isClosed = true

	directConns := make([]protocol.ProtoConn, 0, len(c.directConns)*3)
	for _, set := range c.directConns {
		for _, entry := range set {
			directConns = append(directConns, entry.Conn)
		}
	}

	c.mu.Unlock()

	_ = c.directPart.Close()

	// Signal to the server and direct conns that the client is leaving.
	// Give it 5 seconds to respond before closing the connections.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		var byeWg sync.WaitGroup
		byeWg.Go(func() {
			_, _ = c.serverConn.SendAndReceive(pb.MsgType_MSG_TYPE_BYE, &pb.MsgBye{})
		})
		for _, conn := range directConns {
			byeWg.Go(func() {
				_, _ = conn.SendAndReceive(pb.MsgType_MSG_TYPE_BYE, &pb.MsgBye{})
			})
		}
		byeWg.Wait()
		cancel()
	}()
	<-timeoutCtx.Done()

	var closeWg sync.WaitGroup
	closeWg.Go(func() {
		_ = c.serverConn.CloseWithReason("goodbye")
	})
	for _, conn := range directConns {
		closeWg.Go(func() {
			_ = conn.CloseWithReason("goodbye")
		})
	}
	closeWg.Wait()

	c.ctxCancel()

	return nil
}

func (c *Conn) isErrProxyPeerUnreachable(err error) bool {
	if streamErr, ok := errors.AsType[*quic.StreamError](err); ok {
		return streamErr.ErrorCode == protocol.ProxyPeerUnreachableStreamErrorCode
	}
	return false
}

// openC2cBidi opens a proxied bidi to a destination peer.
// If the peer is definitely unreachable, returns protocol.ErrPeerUnreachable.
// The caller should defensively call isErrProxyPeerUnreachable on the error checks for bidi reads.
func (c *Conn) openProxiedC2cBidi(username common.NormalizedUsername) (protocol.ProtoBidi, error) {
	bidi, err := c.serverConn.OpenBidiWithMsg(pb.MsgType_MSG_TYPE_OPEN_OUTBOUND_PROXY, &pb.MsgOpenOutboundProxy{
		TargetUsername: username.String(),
	})
	if err != nil {
		if c.isErrProxyPeerUnreachable(err) {
			return protocol.ProtoBidi{}, protocol.ErrPeerUnreachable
		}
		if _, ok := errors.AsType[*quic.ApplicationError](err); ok {
			// Other side closed, and we didn't know about it until now.
			_ = c.Close()
			return protocol.ProtoBidi{}, ErrRoomConnClosed
		}

		return protocol.ProtoBidi{}, err
	}

	return bidi, nil
}

func (c *Conn) tryDirectConnect(
	hasFailedOutgoing bool,
	hasFailedConnectToMe bool,
	username common.NormalizedUsername,
	selfMethods []*pb.ConnMethod,
) (protocol.ProtoConn, error) {
	c.mu.Lock()
	c.pendingDirectConns[username] = struct{}{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pendingDirectConns, username)
		c.mu.Unlock()
	}()

	timeoutCtx, ctxCancel := context.WithTimeout(c.Context, c.directOutgoingTimeout)
	defer ctxCancel()

	var directConn protocol.ProtoConn
	var connErr error

	// Have we already tried and failed to connect to this peer?
	if hasFailedOutgoing {
		goto tryConnectToMe
	}

	// Try to connect directly.
	directConn, _, connErr = c.tryConnectToPeer(timeoutCtx, username)
	if connErr != nil {
		// Was the client not online?
		if protoErr, ok := errors.AsType[protocol.ProtoMsgError](connErr); ok {
			if protoErr.Msg.Type == pb.ErrType_ERR_TYPE_CLIENT_NOT_ONLINE {
				// The client was offline.
				// Just return the error as-is.
				// Do not cache failure.
				return nil, connErr
			}
		}

		// Record this failure.
		c.mu.Lock()
		c.directConnectOutgoingFailures[username] = struct{}{}
		c.mu.Unlock()

		if errors.Is(connErr, errNoPeerMethods) {
			// No peer methods.
			// Try to have the peer connect to us.
			goto tryConnectToMe
		}

		c.logger.Warn("all methods failed to connect to peer",
			"service", "room.Conn",
			"room", c.RoomName.String(),
			"peer", username.String(),
			"err", connErr,
		)

		// Oh well.
		// Let's try to have the peer connect to us.
		goto tryConnectToMe
	}

	// Successfully made direct connection!
	return directConn, nil

tryConnectToMe:

	// The heuristic follows these steps in order:
	//  - Do we have a cached CONNECT_TO_ME failure? If so, proxy.
	//  - Do we have any verified IP methods? If so, CONNECT_TO_ME.
	//  - Do we have any Yggdrasil methods? If so, CONNECT_TO_ME.
	//  - If none of the above, proxy.

	if hasFailedConnectToMe {
		// The client tried and failed to connect to us before.
		// Fall back to proxy.
		return nil, nil
	}

	for _, method := range selfMethods {
		if method.Type == pb.ConnMethodType_CONN_METHOD_TYPE_IP && method.IsServerVerified {
			goto connectToMe
		}
		if method.Type == pb.ConnMethodType_CONN_METHOD_TYPE_YGGDRASIL {
			goto connectToMe
		}
		if method.Type == pb.ConnMethodType_CONN_METHOD_TYPE_NAT_HOLEPUNCH {
			goto connectToMe
		}
	}

	c.logger.Warn("no suitable self method found, will not ask peer to connect to us",
		"service", "room.Conn",
		"room", c.RoomName.String(),
		"peer", username.String(),
	)

	// Record this failure.
	c.mu.Lock()
	c.directConnectToMeFailures[username] = struct{}{}
	c.mu.Unlock()

	// No suitable self method found, otherwise would have jumped to connectToMe.
	// Fall back to proxy.
	return nil, nil

connectToMe:
	c.logger.Info("asking client to connect to us",
		"service", "room.Conn",
		"room", c.RoomName.String(),
		"peer", username.String(),
	)

	// Ask the peer to connect to us.
	bidi, err := c.openProxiedC2cBidi(username)
	if err != nil {
		return nil, err
	}
	err = bidi.Write(pb.MsgType_MSG_TYPE_CONNECT_TO_ME, &pb.MsgConnectToMe{})
	if err != nil {
		if c.isErrProxyPeerUnreachable(err) {
			return nil, protocol.ErrPeerUnreachable
		}
		_ = bidi.Close()
		return nil, err
	}
	ctmRes, err := protocol.ReadExpect[*pb.MsgDirectConnResult](bidi, pb.MsgType_MSG_TYPE_DIRECT_CONN_RESULT)
	if err != nil {
		if c.isErrProxyPeerUnreachable(err) {
			return nil, protocol.ErrPeerUnreachable
		}
		_ = bidi.Close()
		return nil, err
	}
	if ctmRes.Payload.Result != pb.ConnResult_CONN_RESULT_OK {
		_ = bidi.Close()

		c.logger.Warn("peer said they could not connect to us",
			"service", "room.Conn",
			"room", c.RoomName.String(),
			"peer", username.String(),
			"result", ctmRes.Payload.Result.String(),
		)

		// The peer could not connect.
		// Record this to save time later.
		c.mu.Lock()
		c.directConnectToMeFailures[username] = struct{}{}
		c.mu.Unlock()
		c.logger.Warn("we asked a peer to connect to us, but it could not",
			"service", "room.Conn",
			"room", c.RoomName.String(),
			"peer", username.String(),
			"result", ctmRes.Payload.Result.String(),
		)

		// Fall back to proxy.
		return nil, nil
	}

	// The peer said they were able to connect to us.
	// Check if the connection is active.
	existing := c.GetDirectConns(username)
	if len(existing) == 0 {
		c.logger.Warn("a peer said they connected to us, but no connection was found",
			"service", "room.Conn",
			"room", c.RoomName.String(),
			"peer", username.String(),
		)

		// Fall back to proxy.
		return nil, nil
	}

	c.logger.Info("peer successfully connected to us",
		"service", "room.Conn",
		"room", c.RoomName.String(),
		"peer", username.String(),
	)

	// The peer successfully connected to us!
	return existing[0].Conn, nil
}

// openC2cBidiWithMsg opens a bidi to a destination peer.
// If the peer is definitely unreachable, returns protocol.ErrPeerUnreachable.
// It may not return an error if the peer is unreachable immediately, but read methods
// will most likely return protocol.ErrPeerUnreachable later if the peer is unreachable.
//
// If forceProxy is true, it will always proxy to the peer instead of using a direct connection.
// It may still fall back to proxying if no direct connection method is available.
func (c *Conn) openC2cBidiWithMsg(
	username common.NormalizedUsername,
	typ pb.MsgType,
	msg proto.Message,
	connMode C2cConnMode,
) (protocol.ProtoBidi, error) {
	var directConn protocol.ProtoConn
	if connMode != C2cConnModeAlwaysProxy && !c.directMgr.IsDisabled() {
		// Collect information that will be useful for helping us connect.
		existing := c.GetDirectConns(username)
		c.mu.RLock()
		selfMethods := make([]*pb.ConnMethod, 0, len(c.directSelfMethods))
		for _, method := range c.directSelfMethods {
			selfMethods = append(selfMethods, method)
		}
		_, hasFailedConnectToMe := c.directConnectToMeFailures[username]
		_, hasFailedOutgoing := c.directConnectOutgoingFailures[username]
		_, hasPendingConn := c.pendingDirectConns[username]
		c.mu.RUnlock()

		// Are we already connected?
		if len(existing) > 0 {
			directConn = existing[0].Conn
			goto openBidi
		}

		// If we are already pending a connection, just fallback on proxy immediately
		if connMode == C2cConnModeQuickFallback {
			if !hasPendingConn {
				// Connection will get adopted automatically if successful.
				go func() {
					_, err := c.tryDirectConnect(
						hasFailedOutgoing,
						hasFailedConnectToMe,
						username,
						selfMethods,
					)
					if err != nil {
						c.logger.Error("background direct connection failed",
							"service", "room.Conn",
							"room", c.RoomName.String(),
							"peer", username.String(),
							"err", err,
						)
					}
				}()
			}

			// Connection kicked off in the background, but fall back to proxied for this request.
			goto openBidi
		}

		// Try to connect blocking.
		var err error
		directConn, err = c.tryDirectConnect(
			hasFailedOutgoing,
			hasFailedConnectToMe,
			username,
			selfMethods,
		)
		if err != nil {
			return protocol.ProtoBidi{}, err
		}

		goto openBidi
	}

openBidi:
	var bidi protocol.ProtoBidi
	var err error
	if directConn == nil {
		bidi, err = c.openProxiedC2cBidi(username)
		if err != nil {
			return protocol.ProtoBidi{}, err
		}
	} else {
		bidi, err = directConn.OpenBidiWithMsg(typ, msg)
		if err != nil {
			return protocol.ProtoBidi{}, err
		}
	}

	err = bidi.Write(typ, msg)
	if err != nil {
		_ = bidi.Close()
		return protocol.ProtoBidi{}, err
	}

	return bidi, nil
}

// GetVirtualC2cConn returns a virtual connection to a peer.
// It does not perform any connection logic, it is simply an adapter for the peer
// logic inside Conn.
//
// Methods on the returned VirtualC2cConn may return protocol.ErrPeerUnreachable if the
// desired peer is unavailable.
//
// Bidis opened by the VirtualC2cConn will use the specified mode.
func (c *Conn) GetVirtualC2cConn(peer common.NormalizedUsername, mode C2cConnMode) VirtualC2cConn {
	return VirtualC2cConn{
		ServerConn: c,
		Username:   peer,
		ConnMode:   mode,
	}
}

// GetOnlineUsers returns a stream of online users.
func (c *Conn) GetOnlineUsers() (protocol.Stream[*pb.MsgOnlineUsers], error) {
	bidi, err := c.serverConn.OpenBidiWithMsg(pb.MsgType_MSG_TYPE_GET_ONLINE_USERS, &pb.MsgGetOnlineUsers{})
	if err != nil {
		return nil, err
	}

	return protocol.NewTransformerStream(
		protocol.NewTypedMsgStream[*pb.MsgOnlineUsers](bidi, pb.MsgType_MSG_TYPE_ONLINE_USERS),
		func(msg *protocol.TypedProtoMsg[*pb.MsgOnlineUsers]) *pb.MsgOnlineUsers {
			return msg.Payload
		},
	), nil
}

// Search requests the server to search all online clients' shares and stream back the results as they come in.
func (c *Conn) Search(query string) (protocol.Stream[*pb.MsgSearchRoomResult], error) {
	bidi, err := c.serverConn.OpenBidiWithMsg(pb.MsgType_MSG_TYPE_SEARCH, &pb.MsgSearch{
		Query: query,
	})
	if err != nil {
		return nil, err
	}
	return protocol.NewTransformerStream(
		protocol.NewTypedMsgStream[*pb.MsgSearchRoomResult](bidi, pb.MsgType_MSG_TYPE_SEARCH_ROOM_RESULT),
		func(msg *protocol.TypedProtoMsg[*pb.MsgSearchRoomResult]) *pb.MsgSearchRoomResult {
			return msg.Payload
		},
	), nil
}

// GetAddrPortForSocket gets the public IP address and port for a socket based on STUN server(s) provided by the server.
// It will modify the socket's read deadline, so the caller may want to reset it after calling this function.
func (c *Conn) GetAddrPortForSocket(sock *net.UDPConn) (addrPort netip.AddrPort, err error) {
	res, err := protocol.SendAndReceiveExpect[*pb.MsgStunServers](
		c.serverConn,
		pb.MsgType_MSG_TYPE_GET_STUN_SERVERS,
		&pb.MsgGetStunServers{},
		pb.MsgType_MSG_TYPE_STUN_SERVERS,
	)
	if err != nil {
		if msgErr, ok := errors.AsType[protocol.ProtoMsgError](err); ok && msgErr.IsUnimplemented() {
			return addrPort, fmt.Errorf("server does not support STUN, it needs to be upgraded")
		}

		return addrPort, fmt.Errorf("could not acquire STUN server list from server: %w", err)
	}
	if len(res.Payload.Addresses) == 0 {
		return addrPort, fmt.Errorf("server returned an empty STUN server list")
	}

	// Retry with escalating deadlines up to 1 second.
	var timeout time.Duration
	for timeout <= time.Second {
		timeout += 250 * time.Millisecond

		err = sock.SetReadDeadline(time.Now().Add(timeout))
		if err != nil {
			return addrPort, fmt.Errorf(`failed to set socket read deadline before racing STUN servers: %w`, err)
		}

		addrPort, err = stun.RaceStunServers(sock, res.Payload.Addresses)
		if err != nil {
			return addrPort, err
		}

		// Try again.
	}

	// If we reached this point, err will be the last error.
	return addrPort, err
}
