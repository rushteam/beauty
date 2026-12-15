module github.com/rushteam/beauty/contrib/mqtt

go 1.26.10

toolchain go1.26.11

require (
	github.com/eclipse/paho.mqtt.golang v1.5.1
	github.com/rushteam/beauty v0.7.3
)

require (
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4 // indirect
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
)

replace github.com/rushteam/beauty => ../../
