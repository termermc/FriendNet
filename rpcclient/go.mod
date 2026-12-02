module friendnet.org/rpcclient

go 1.27.0

require (
	connectrpc.com/connect v1.21.1
	friendnet.org/common v0.0.0
	friendnet.org/protocol v0.0.0
	github.com/chzyer/readline v1.5.1
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	pkg.termer.net/hows v0.0.0-20261202231023-03940b8face5 // indirect
)

replace (
	friendnet.org/common => ../common
	friendnet.org/protocol => ../protocol
)
