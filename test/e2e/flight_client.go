/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	flightHandshakeMethod     = "/arrow.flight.protocol.FlightService/Handshake"
	flightGetFlightInfoMethod = "/arrow.flight.protocol.FlightService/GetFlightInfo"
	flightDoGetMethod         = "/arrow.flight.protocol.FlightService/DoGet"
	cmdStatementQueryTypeURL  = "type.googleapis.com/arrow.flight.protocol.sql.CommandStatementQuery"
)

// rawBytesCodec passes raw protobuf wire payloads over gRPC without codegen.
type rawBytesCodec struct{}

func (rawBytesCodec) Name() string { return "proto" }

func (rawBytesCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("expected *[]byte, got %T", v)
	}
	return *b, nil
}

func (rawBytesCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("expected *[]byte, got %T", v)
	}
	*b = append((*b)[:0], data...)
	return nil
}

// flightSQLClient is a zero-extra-dependency real Arrow Flight SQL wire client
// over TLS for DataSmithOS L4 Application Workload-Driven E2E verification.
type flightSQLClient struct {
	conn *grpc.ClientConn
}

func dialFlightSQL(addr string, caCertPEM []byte, serverName string) (*flightSQLClient, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caCertPEM) {
		return nil, fmt.Errorf("failed to append CA certificate PEM")
	}
	tlsCfg := &tls.Config{
		RootCAs:    pool,
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
	}
	conn, err := grpc.NewClient(
		addr,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})),
	)
	if err != nil {
		return nil, fmt.Errorf("dial Flight SQL %s: %w", addr, err)
	}
	return &flightSQLClient{conn: conn}, nil
}

func (c *flightSQLClient) Close() error {
	return c.conn.Close()
}

// Handshake authenticates with HTTP Basic Auth and returns the stateless Bearer token (`tzt1.`).
func (c *flightSQLClient) Handshake(ctx context.Context, user, password string) (string, uint64, error) {
	creds := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	md := metadata.Pairs("authorization", "Basic "+creds)
	outCtx := metadata.NewOutgoingContext(ctx, md)

	desc := &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}
	stream, err := c.conn.NewStream(outCtx, desc, flightHandshakeMethod)
	if err != nil {
		return "", 0, fmt.Errorf("open Handshake stream: %w", err)
	}
	emptyReq := []byte{}
	if err := stream.SendMsg(&emptyReq); err != nil {
		return "", 0, fmt.Errorf("send HandshakeRequest: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return "", 0, fmt.Errorf("close Handshake send: %w", err)
	}
	hdr, err := stream.Header()
	if err != nil {
		return "", 0, fmt.Errorf("read Handshake headers: %w", err)
	}
	var resp []byte
	for {
		if err := stream.RecvMsg(&resp); err != nil {
			if err == io.EOF {
				break
			}
			return "", 0, fmt.Errorf("recv HandshakeResponse: %w", err)
		}
	}
	var token string
	for _, val := range hdr.Get("authorization") {
		if after, ok := strings.CutPrefix(val, "Bearer "); ok {
			token = strings.TrimSpace(after)
			break
		}
	}
	if token == "" {
		return "", 0, fmt.Errorf("Handshake returned no Bearer token (headers=%v)", hdr)
	}
	lsn := parseHeaderLSN(hdr)
	return token, lsn, nil
}

type flightQueryResult struct {
	Ticket         []byte
	LSN            uint64
	Messages       int
	LastDataHeader []byte
	LastDataBody   []byte
	AllDataBodies  []byte
}

// GetFlightInfo runs CommandStatementQuery (works for Terzo DDL/DML and queries)
// and returns the raw Flight Ticket bytes plus response `x-terzo-lsn`.
func (c *flightSQLClient) GetFlightInfo(
	ctx context.Context,
	token, dbHint string,
	minLSN uint64,
	query string,
) ([]byte, uint64, error) {
	md := metadata.Pairs("authorization", "Bearer "+token)
	if dbHint != "" {
		md.Append("x-terzo-db", dbHint)
	}
	if minLSN > 0 {
		md.Append("x-terzo-min-lsn", strconv.FormatUint(minLSN, 10))
		md.Append("x-terzo-lsn-timeout-ms", "8000")
	}
	outCtx := metadata.NewOutgoingContext(ctx, md)
	reqBytes := encodeStatementQueryDescriptor(query)
	var respBytes []byte
	var hdr metadata.MD
	if err := c.conn.Invoke(outCtx, flightGetFlightInfoMethod, &reqBytes, &respBytes, grpc.Header(&hdr)); err != nil {
		return nil, 0, err
	}
	ticket, err := extractFirstTicket(respBytes)
	if err != nil {
		return nil, parseHeaderLSN(hdr), err
	}
	return ticket, parseHeaderLSN(hdr), nil
}

// DoGet streams Arrow FlightData for a raw Ticket (supports cross-pod TZTK1: tickets).
func (c *flightSQLClient) DoGet(
	ctx context.Context,
	token, dbHint string,
	minLSN uint64,
	rawTicket []byte,
) (*flightQueryResult, error) {
	md := metadata.Pairs("authorization", "Bearer "+token)
	if dbHint != "" {
		md.Append("x-terzo-db", dbHint)
	}
	if minLSN > 0 {
		md.Append("x-terzo-min-lsn", strconv.FormatUint(minLSN, 10))
		md.Append("x-terzo-lsn-timeout-ms", "8000")
	}
	outCtx := metadata.NewOutgoingContext(ctx, md)

	desc := &grpc.StreamDesc{ServerStreams: true}
	stream, err := c.conn.NewStream(outCtx, desc, flightDoGetMethod)
	if err != nil {
		return nil, fmt.Errorf("open DoGet stream: %w", err)
	}
	var ticketMsg []byte
	ticketMsg = protowire.AppendTag(ticketMsg, 1, protowire.BytesType)
	ticketMsg = protowire.AppendBytes(ticketMsg, rawTicket)
	if err := stream.SendMsg(&ticketMsg); err != nil {
		return nil, fmt.Errorf("send Ticket: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return nil, fmt.Errorf("close DoGet send: %w", err)
	}
	hdr, _ := stream.Header()
	res := &flightQueryResult{Ticket: rawTicket, LSN: parseHeaderLSN(hdr)}
	for {
		var msg []byte
		if err := stream.RecvMsg(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("recv FlightData: %w", err)
		}
		res.Messages++
		header, body := extractFlightDataParts(msg)
		if len(body) > 0 {
			res.LastDataHeader = header
			res.LastDataBody = body
			res.AllDataBodies = append(res.AllDataBodies, body...)
		}
	}
	return res, nil
}

// Execute runs GetFlightInfo + DoGet against this connection.
func (c *flightSQLClient) Execute(
	ctx context.Context,
	token, dbHint string,
	minLSN uint64,
	query string,
) (*flightQueryResult, error) {
	ticket, lsn, err := c.GetFlightInfo(ctx, token, dbHint, minLSN, query)
	if err != nil {
		return nil, err
	}
	if len(ticket) == 0 {
		return &flightQueryResult{LSN: lsn}, nil
	}
	res, err := c.DoGet(ctx, token, dbHint, minLSN, ticket)
	if err != nil {
		return nil, err
	}
	if res.LSN < lsn {
		res.LSN = lsn
	}
	return res, nil
}

// decodeScalarInt64 extracts the 64-bit little-endian integer from a single-row
// Arrow IPC Int64 FlightData RecordBatch using the FlatBuffers Buffer metadata
// in data_header so any Arrow buffer alignment (8-byte or 64-byte) and optional
// validity bitmap are handled accurately.
func decodeScalarInt64(res *flightQueryResult) (int64, error) {
	if res == nil || len(res.LastDataBody) < 8 {
		return 0, fmt.Errorf("arrow data_body too short for Int64 scalar")
	}
	offset, length, err := lastRecordBatchBufferSpan(res.LastDataHeader)
	if err != nil {
		return 0, fmt.Errorf("parse arrow RecordBatch header (%d bytes): %w", len(res.LastDataHeader), err)
	}
	if length < 8 || offset > uint64(len(res.LastDataBody)) || offset+8 > uint64(len(res.LastDataBody)) {
		return 0, fmt.Errorf(
			"arrow Int64 buffer out of range (offset=%d len=%d body=%d)",
			offset, length, len(res.LastDataBody),
		)
	}
	val := binary.LittleEndian.Uint64(res.LastDataBody[offset : offset+8])
	return int64(val), nil // #nosec G115 -- bit-preserving reinterpret of little-endian signed int64
}

// lastRecordBatchBufferSpan reads Message.header(RecordBatch).buffers[last]
// from an Arrow IPC FlatBuffers Message payload (Message.fbs).
func lastRecordBatchBufferSpan(hdr []byte) (uint64, uint64, error) {
	if len(hdr) < 8 {
		return 0, 0, fmt.Errorf("header too short")
	}
	root := int(binary.LittleEndian.Uint32(hdr[0:4]))
	hdrLoc, ok := fbTableField(hdr, root, 2) // Message.header union table
	if !ok || hdrLoc+4 > len(hdr) {
		return 0, 0, fmt.Errorf("missing Message.header table")
	}
	rbPos := hdrLoc + int(binary.LittleEndian.Uint32(hdr[hdrLoc:hdrLoc+4]))
	bufsLoc, ok := fbTableField(hdr, rbPos, 2) // RecordBatch.buffers vector
	if !ok || bufsLoc+4 > len(hdr) {
		return 0, 0, fmt.Errorf("missing RecordBatch.buffers vector")
	}
	vecPos := bufsLoc + int(binary.LittleEndian.Uint32(hdr[bufsLoc:bufsLoc+4]))
	if vecPos < 0 || vecPos+4 > len(hdr) {
		return 0, 0, fmt.Errorf("buffers vector out of bounds")
	}
	vecLen := int(binary.LittleEndian.Uint32(hdr[vecPos : vecPos+4]))
	if vecLen < 1 {
		return 0, 0, fmt.Errorf("RecordBatch has no buffers")
	}
	elemPos := vecPos + 4 + (vecLen-1)*16
	if elemPos < 0 || elemPos+16 > len(hdr) {
		return 0, 0, fmt.Errorf("last Buffer struct out of bounds")
	}
	bufOff := binary.LittleEndian.Uint64(hdr[elemPos : elemPos+8])
	bufLen := binary.LittleEndian.Uint64(hdr[elemPos+8 : elemPos+16])
	return bufOff, bufLen, nil
}

func fbTableField(buf []byte, tablePos, fieldIdx int) (int, bool) {
	if tablePos < 0 || tablePos+4 > len(buf) {
		return 0, false
	}
	rawRel := binary.LittleEndian.Uint32(buf[tablePos : tablePos+4])
	vtableRel := int(int32(rawRel)) // #nosec G115 -- FlatBuffers soffset_t is signed int32
	vtable := tablePos - vtableRel
	if vtable < 0 || vtable+4 > len(buf) {
		return 0, false
	}
	vtableSize := int(binary.LittleEndian.Uint16(buf[vtable : vtable+2]))
	entry := 4 + fieldIdx*2
	if entry+2 > vtableSize || vtable+entry+2 > len(buf) {
		return 0, false
	}
	rel := int(binary.LittleEndian.Uint16(buf[vtable+entry : vtable+entry+2]))
	if rel == 0 {
		return 0, false
	}
	return tablePos + rel, true
}

func encodeStatementQueryDescriptor(query string) []byte {
	var cmd []byte
	cmd = protowire.AppendTag(cmd, 1, protowire.BytesType)
	cmd = protowire.AppendString(cmd, query)

	var anyMsg []byte
	anyMsg = protowire.AppendTag(anyMsg, 1, protowire.BytesType)
	anyMsg = protowire.AppendString(anyMsg, cmdStatementQueryTypeURL)
	anyMsg = protowire.AppendTag(anyMsg, 2, protowire.BytesType)
	anyMsg = protowire.AppendBytes(anyMsg, cmd)

	var desc []byte
	desc = protowire.AppendTag(desc, 1, protowire.VarintType)
	desc = protowire.AppendVarint(desc, 2) // FlightDescriptor.CMD = 2
	desc = protowire.AppendTag(desc, 2, protowire.BytesType)
	desc = protowire.AppendBytes(desc, anyMsg)
	return desc
}

func extractFirstTicket(flightInfo []byte) ([]byte, error) {
	b := flightInfo
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, fmt.Errorf("invalid FlightInfo protobuf tag")
		}
		b = b[n:]
		if num == 3 && typ == protowire.BytesType {
			ep, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, fmt.Errorf("invalid FlightEndpoint bytes")
			}
			if ticket := extractTicketFromEndpoint(ep); len(ticket) > 0 {
				return ticket, nil
			}
			b = b[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return nil, fmt.Errorf("invalid FlightInfo field %d", num)
		}
		b = b[m:]
	}
	return nil, nil
}

func extractTicketFromEndpoint(ep []byte) []byte {
	for len(ep) > 0 {
		num, typ, n := protowire.ConsumeTag(ep)
		if n < 0 {
			return nil
		}
		ep = ep[n:]
		if num == 1 && typ == protowire.BytesType {
			tMsg, m := protowire.ConsumeBytes(ep)
			if m < 0 {
				return nil
			}
			for len(tMsg) > 0 {
				tn, tt, tnLen := protowire.ConsumeTag(tMsg)
				if tnLen < 0 {
					return nil
				}
				tMsg = tMsg[tnLen:]
				if tn == 1 && tt == protowire.BytesType {
					raw, rm := protowire.ConsumeBytes(tMsg)
					if rm >= 0 {
						out := make([]byte, len(raw))
						copy(out, raw)
						return out
					}
				}
				skip := protowire.ConsumeFieldValue(tn, tt, tMsg)
				if skip < 0 {
					return nil
				}
				tMsg = tMsg[skip:]
			}
			ep = ep[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, ep)
		if m < 0 {
			return nil
		}
		ep = ep[m:]
	}
	return nil
}

func extractFlightDataParts(msg []byte) ([]byte, []byte) {
	var header, body []byte
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return header, body
		}
		msg = msg[n:]
		if typ == protowire.BytesType && (num == 2 || num == 1000) {
			raw, m := protowire.ConsumeBytes(msg)
			if m < 0 {
				return header, body
			}
			cp := make([]byte, len(raw))
			copy(cp, raw)
			if num == 2 {
				header = cp
			} else {
				body = cp
			}
			msg = msg[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, msg)
		if m < 0 {
			return header, body
		}
		msg = msg[m:]
	}
	return header, body
}

func parseHeaderLSN(hdr metadata.MD) uint64 {
	for _, val := range hdr.Get("x-terzo-lsn") {
		if n, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// portForwardHandle manages a background `kubectl port-forward` tunnel for live
// data-plane Flight SQL traffic into Kubernetes Services inside Kind.
type portForwardHandle struct {
	cmd  *exec.Cmd
	addr string
}

func startServicePortForward(svcName string) (*portForwardHandle, error) {
	const remotePort = 50051
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	// #nosec G204 -- svcName and port are fixed E2E test constants.
	cmd := exec.Command(
		"kubectl", "port-forward", "-n", "default",
		"svc/"+svcName, fmt.Sprintf("%d:%d", localPort, remotePort),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start port-forward svc/%s: %w", svcName, err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return &portForwardHandle{cmd: cmd, addr: addr}, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return nil, fmt.Errorf("port-forward svc/%s (%s) never became reachable: %s", svcName, addr, stderr.String())
}

func (p *portForwardHandle) Stop() {
	if p != nil && p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
}
