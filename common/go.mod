module friendnet.org/common

go 1.27.0

require (
	connectrpc.com/connect v1.21.1
	friendnet.org/protocol v0.0.0
	github.com/coder/websocket v1.8.15
	golang.org/x/net v0.63.0
	pkg.termer.net/hows v0.0.0-20261202231023-03940b8face5
	pkg.termer.net/phc-password v1.2.0
)

require (
	buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go v1.36.12-20260825204119-511051f7f437.1 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace friendnet.org/protocol => ../protocol
