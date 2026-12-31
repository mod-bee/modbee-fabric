# ModBee fabric

The industrial protocols of ModBee, in Go, on the [ot-fabric](https://github.com/otfabric) stacks: one module that the
**ModBee edge gateway** and the **ModBee PLC** (its Linux runtime) both build on, so a fix lands once for both.

| Folder | What it is |
|---|---|
| `sdk/` | The Go driver SDK (Apache-2.0, `sdk/LICENSE`): a protocol is a dialer of connections that read and write items (`driver`), the gRPC contract `driver.proto` v1 (`proto/`, generated into `pb`, its messages, and `pb/pbgrpc`, its service), a driver plugin's gRPC server of a `driver.Host` (`grpchost`), and the local sockets a driver host listens on (`ipc`). Driver plugins of the gateway are written against it |
| `protocols/<name>` | Each protocol's client (a `driver.Protocol`: connect, read, write, browse, subscribe) and its server role (`<name>server`: the controller as the device or server a master reads) |
| `plc/`, `plc/roles` | The ModBee PLC's fabric program (`plc.Main`, which `modbee-plc-fabric` calls): the wire to the Linux runtime (the PLC's `ide/docs/spec/fabric.md`), and its roles, one per protocol id of the IDE: the clients (`opcua-client`, `opcua-pubsub`, `ethernetip-scanner`, `profinet-controller`, `bacnet-client`, `canopen-master`, `s7-client`, `dnp3-master`, `iec104-client`, `iec61850-client`, `iec61850-goose-subscriber`, `iec61850-sv-subscriber`, `knx-client`) on the drivers above, the servers (`opcua-server`, `ethernetip-adapter`, `profinet-device`, `bacnet-server`, `canopen-node`, `s7-server`, `dnp3-outstation`, `iec104-server`, `iec61850-server`, `knx-device`) and the publishers (`opcua-publisher`, `iec61850-goose-publisher`) |
| `vpn`, `cmd/modbee-vpn` | Remote access to a device and the networks it is on, over WireGuard: the device's end (`Site`) and the person's, inside a program (`Client`) or as a network adapter (`Adapter`). `modbee-vpn client` is the program on the person's computer: requests and answers as JSON lines on stdin and stdout. On Windows the adapter needs `wintun.dll` beside the program |
| `vpn/rig` | `vpn/rig/run.sh` proves the network adapter on Linux in docker containers and networks of its own, which it removes (`NET_ADMIN` and `/dev/net/tun` in the person's container only) |
| `netprobe`, `netprobe/maker` | Polite questions to a plant's network (ping, who has an address, a port, a scan, the way), all through one budget, and who made a device by its hardware address (the list from the npm package `oui-data`, BSD-2-Clause) |
| `internal/addresscases` | The address cases every protocol's `Validate` must agree with (`address-cases.json`, the same file as the gateway's catalog, which the platform checks) |
| `internal/rig` | Finds the platform's test rig for the tests that need its simulators or third-party files |

## Protocols

| Protocol | Client role | Server / device role | Stack |
|---|---|---|---|
| OPC UA, OPC UA PubSub | `opcua` | `opcuaserver` | go-opcua |
| EtherNet/IP (Logix tags, CIP objects, Class 1 I/O) | `logix`, `ethernetipio` | `ethernetipserver` | go-ethernetip |
| PROFINET IO | `profinet` (IO controller) | `profinetserver` (IO device) | go-profinet |
| BACnet/IP, BACnet/SC | `bacnet` | `bacnetserver` | go-bacnet |
| CANopen | `canopen` (master) | `canopenserver` (node) | go-canopen, go-canbus |
| J1939 | `j1939` | `j1939server` (device) | go-canbus |
| UDS and OBD-II over CAN and Ethernet (DoIP) | `uds` | `udsserver` (control unit) | go-canbus; DoIP is `doip` here |
| CAN (raw frames, DBC/KCD/ARXML) | `can` | `canserver` | go-canbus |
| Beckhoff ADS (TwinCAT 2 and 3) | `ads` | `adsserver` | go-ads |
| S7 | `s7` | `s7server` | go-s7comm |
| DNP3 | `dnp3` (master) | `dnp3server` (outstation) | go-dnp3 |
| IEC 60870-5-101/102/103/104 | `iec101` … `iec104` | `iec101server` … `iec104server` | go-iec60870-5 |
| IEC 61850 (MMS, GOOSE, SV) | `iec61850` | `iec61850server` | go-iec61850 |
| KNXnet/IP | `knx` | `knxserver` | go-knx |
| Modbus TCP/RTU | `modbus` | `modbusserver` | go-modbus |
| IEEE 2030.5, OpenADR, OCPP | `ieee20305`, `openadr`, `ocpp` | `…server`, `ocppstation` | go-ieee20305, go-openadr, go-ocpp |
| SNMP, serial text | `snmp`, `serialtext` | | gosnmp, go-serial |
| Watching a network (ping, a port, who has an address) | `network` | | `netprobe`, its own |
| Network cameras (ONVIF; RTSP addresses alone) | `camera` | | its own SOAP client |

`protocols/camera/cmd/camera-standin` is a network camera that is not there, for a rig or by hand:
`go run ./protocols/camera/cmd/camera-standin -http :8000 -rtsp :8554 -user admin -password secret` (`-h` lists the faults
it can have); `-no-onvif -rtsp-streams /live/main=1920x1080,/live/sub=640x360` is one without ONVIF.
With `-main protocols/camera/standin/testdata/main.h264 -small protocols/camera/standin/testdata/small.h264` (or the
`.ivf` ones, VP8) its streams play those films in a loop, over TCP, and it prints a line when somebody starts or stops
watching; without a film they have no picture.

A server role takes its map (`SetConfig`), the values it serves (`SetValues`) and a `Writer` for what a master writes;
`Run` in each server package is how the gateway's process feeds it from gateway-core. `northbound` holds what the
server roles share.

## Build and test

Go 1.27.5.

```bash
go vet ./... && GOOS=windows go vet ./...
go test ./...
go test -tags rig ./...     # against the platform's rig: docker compose -f modbee-iot-platform/edge/rig/docker-compose.yml up -d
```

Tests that need the rig's files or simulators look for it in `MODBEE_RIG` or in a checkout of `modbee-iot-platform`
beside this one, and skip, saying so, without it (p-net's sample GSDML, RT-Labs, GPL-3.0 or commercial, is one: it
is not carried here).

`go.mod` pins each ot-fabric stack; a stack with a fix not yet released upstream is replaced by its fork. A replace
holds only for this module's own builds and tests: a module that builds on this one (the gateway, the PLC's fabric
program) carries the same replace lines.

Regenerate `sdk/pb` (the messages) and `sdk/pb/pbgrpc` (the gRPC service, apart so that a program that imports only
the messages does not link gRPC) after changing `sdk/proto/driver.proto`, with protoc, protoc-gen-go v1.36.12 and
protoc-gen-go-grpc v1.6.1 on PATH: `go generate ./sdk/pb/...`, which runs, from `sdk/pb` and `sdk/pb/pbgrpc`:

```bash
protoc -I ../proto --go_out=. --go_opt=paths=source_relative --go_opt=Mdriver.proto=github.com/mod-bee/modbee-fabric/sdk/pb driver.proto
protoc -I ../../proto --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=Mdriver.proto=github.com/mod-bee/modbee-fabric/sdk/pb/pbgrpc driver.proto
```

The service is generated as if `driver.proto` belonged to `pbgrpc`; `pbgrpc/messages.go` names pb's messages there.

## Licence

AGPL-3.0-only (`LICENSE`), except `sdk/` (Apache-2.0, `sdk/LICENSE`). The ot-fabric stacks are MIT.
