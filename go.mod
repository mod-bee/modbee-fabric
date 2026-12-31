module github.com/mod-bee/modbee-fabric

go 1.27.5

require (
	github.com/Microsoft/go-winio v0.6.4
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/cloudflare/circl v1.6.5
	github.com/coder/websocket v1.8.15
	github.com/gosnmp/gosnmp v1.47.0
	github.com/otfabric/go-ads v1.0.0
	github.com/otfabric/go-bacnet v0.27.0
	github.com/otfabric/go-bacnet/scws v0.6.0
	github.com/otfabric/go-canbus v0.15.0
	github.com/otfabric/go-canopen v0.12.0
	github.com/otfabric/go-dnp3 v1.26.1
	github.com/otfabric/go-ethernetip v0.23.0
	github.com/otfabric/go-iec60870-5 v0.25.1
	github.com/otfabric/go-iec61850 v1.39.1
	github.com/otfabric/go-iec61850-model v0.10.3
	github.com/otfabric/go-ieee20305 v0.18.1
	github.com/otfabric/go-ieee20305/tlsccm v0.8.0
	github.com/otfabric/go-knx v0.22.0
	github.com/otfabric/go-mms v1.28.2
	github.com/otfabric/go-modbus v1.35.1
	github.com/otfabric/go-ocpp v0.10.0
	github.com/otfabric/go-opcua v1.96.4
	github.com/otfabric/go-openadr v0.17.0
	github.com/otfabric/go-profinet v0.34.2
	github.com/otfabric/go-s7comm v0.28.0
	github.com/otfabric/go-serial v0.7.0
	github.com/otfabric/go-sunspec v0.21.0
	golang.org/x/crypto v0.59.0
	golang.org/x/net v0.63.0
	golang.org/x/sys v0.50.0
	golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee
	google.golang.org/grpc v1.84.0
	google.golang.org/protobuf v1.36.12
	gvisor.dev/gvisor v0.0.0-20261224034646-b1507870c4d3
)

require (
	github.com/google/btree v1.1.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/otfabric/go-cotp v1.4.4 // indirect
	github.com/otfabric/go-tpkt v1.2.2 // indirect
	golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.15.0 // indirect
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260706201446-f0a921348800 // indirect
)

replace github.com/otfabric/go-dnp3 => github.com/MatthewReed303/go-dnp3 v1.15.1-0.20261218074059-16f9bf22257b

replace github.com/otfabric/go-opcua => github.com/MatthewReed303/go-opcua v1.55.1-0.20261231081445-9488a8af47c1

replace github.com/otfabric/go-sunspec => github.com/MatthewReed303/go-sunspec v0.18.1-0.20261231081643-ebbd0fc07e68

replace github.com/otfabric/go-iec60870-5 => github.com/MatthewReed303/go-iec60870-5 v0.9.1-0.20261231081716-ae31850b9ddd

replace github.com/otfabric/go-iec61850 => github.com/MatthewReed303/go-iec61850 v1.35.1-0.20261231081649-d6f4a3a99434

replace github.com/otfabric/go-profinet => github.com/MatthewReed303/go-profinet v0.33.2-0.20261231081427-8c86ce81e249

replace github.com/otfabric/go-bacnet => github.com/MatthewReed303/go-bacnet v0.10.1-0.20261231081655-4df7b9a63c4c

replace github.com/otfabric/go-ads => github.com/MatthewReed303/go-ads v1.0.1-0.20261231031916-640d6c455f8b

replace github.com/otfabric/go-modbus => github.com/MatthewReed303/go-modbus v1.17.1-0.20261231081047-3ed94cc235d6
