// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package driver is the Go SDK for a ModBee gateway driver: a protocol is a Protocol (its catalog entry, address
// validation, Dial), a connection is a Conn (Identity, Read, Write, Close) and may also be a Browser or a Subscriber.
// A Host serves them as driver.proto v1 (package grpchost: over gRPC on the endpoint the gateway's agent gives the
// process; or in-process, its methods called), and does everything else every driver needs: the link states and
// reconnect with backoff, per-item quality when the device is gone, write read-back, polled scan classes or native
// subscriptions, change-only batches, health. The gateway's own drivers are built on it exactly as a third party's are.
package driver

// Contract is the driver.proto this SDK speaks.
const Contract = "driver.proto/v1"
