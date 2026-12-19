/*
Copyright 2017 The Kubernetes Authors.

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

package tcpproxy

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"

	"k8s.io/klog/v2"

	"pault.ag/go/sniff/parser"
)

// TCPServer describes a server that works in passthrough mode.
type TCPServer struct {
	Hostname      string
	IP            string
	Port          int
	ProxyProtocol bool
}

// TCPProxy describes the passthrough servers and a default as catch all.
type TCPProxy struct {
	ServerList []*TCPServer
	Default    *TCPServer
}

// Get returns the TCPServer to use for a given host.
func (p *TCPProxy) Get(host string) *TCPServer {
	if p.ServerList == nil {
		return p.Default
	}

	for _, s := range p.ServerList {
		if s.Hostname == host {
			return s
		}
	}

	return p.Default
}

const (
	tlsRecordHeaderLen  = 5
	tlsMaxRecordLen     = 16384 // a TLS record's payload, at most 2^14 bytes
	tlsRecordHandshake  = 0x16
	clientHelloDeadline = 60 * time.Second // as nginx's ssl_handshake_timeout
)

// readClientHello reads the client's first TLS record, its ClientHello, into
// buf: what the first Read returns and, for a TLS handshake record, more until
// the record is complete (at most buf). One Read is often not enough: with a
// post-quantum key share (X25519MLKEM768) the ClientHello is larger than a TCP
// segment, and the SNI parser cannot read the extensions of a record cut short,
// so such a connection would go to the default server. Anything that is not a
// TLS handshake is returned as the first Read returned it.
func readClientHello(conn net.Conn, buf []byte) (int, error) {
	n, err := conn.Read(buf)
	if err != nil || n == 0 || buf[0] != tlsRecordHandshake {
		return n, err
	}
	for n < tlsRecordHeaderLen && err == nil { // the header holds the record's length
		var m int
		m, err = conn.Read(buf[n:tlsRecordHeaderLen])
		n += m
	}
	if err != nil {
		return n, err
	}
	want := min(tlsRecordHeaderLen+int(binary.BigEndian.Uint16(buf[3:tlsRecordHeaderLen])), len(buf))
	for n < want && err == nil {
		var m int
		m, err = conn.Read(buf[n:want])
		n += m
	}
	return n, err
}

// Handle reads enough information from the connection to extract the hostname
// and open a connection to the passthrough server.
func (p *TCPProxy) Handle(conn net.Conn) {
	// The ClientHello parser (pault.ag/go/sniff) slices by lengths taken from the ClientHello without
	// bounding them against the data read, so a malformed ClientHello (e.g. an SNI extension length that
	// exceeds the bytes received) panics with "slice bounds out of range". This connection runs in a bare
	// goroutine with no other recover, so that panic would crash the whole controller. Recover here so one
	// malformed connection is dropped and logged instead. Registered first, it runs last and catches the
	// panic while the Close() defers below still run during unwinding.
	defer func() {
		if r := recover(); r != nil {
			klog.Warningf("recovered while handling an SSL passthrough connection from %v: %v", conn.RemoteAddr(), r)
		}
	}()
	defer conn.Close()
	// See: https://www.ibm.com/docs/en/ztpf/1.1.0.15?topic=sessions-ssl-record-format
	data := make([]byte, tlsRecordHeaderLen+tlsMaxRecordLen)

	// The whole ClientHello record, not only the first Read (readClientHello), within a deadline. A read that
	// ends early (the deadline, the client closing) still passes on what came, as a single Read did.
	if err := conn.SetReadDeadline(time.Now().Add(clientHelloDeadline)); err != nil {
		klog.V(4).ErrorS(err, "Error setting a read deadline on the connection")
	}
	length, err := readClientHello(conn, data)
	if derr := conn.SetReadDeadline(time.Time{}); derr != nil {
		klog.V(4).ErrorS(derr, "Error clearing the read deadline of the connection")
	}
	if length == 0 {
		klog.V(4).ErrorS(err, "Error reading data from the connection")
		return
	}
	if err != nil {
		klog.V(4).InfoS("ClientHello incomplete", "bytes", length, "error", err)
	}

	proxy := p.Default
	// Parse only the bytes read: the zero padding past them would match a stale/empty SNI.
	hostname, err := parser.GetHostname(data[:length])
	if err == nil {
		klog.V(4).InfoS("TLS Client Hello", "host", hostname)
		proxy = p.Get(hostname)
	}

	if proxy == nil {
		klog.V(4).InfoS("There is no configured proxy for SSL connections.")
		return
	}

	hostPort := net.JoinHostPort(proxy.IP, fmt.Sprintf("%v", proxy.Port))
	klog.V(4).InfoS("passing to", "hostport", hostPort)
	clientConn, err := net.Dial("tcp", hostPort)
	if err != nil {
		klog.V(4).ErrorS(err, "error dialing proxy", "ip", proxy.IP, "port", proxy.Port, "hostname", proxy.Hostname)
		return
	}
	defer clientConn.Close()

	if proxy.ProxyProtocol {
		// write out the Proxy Protocol header
		localAddr, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok {
			klog.Errorf("unexpected type: %T", conn.LocalAddr())
		}
		remoteAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok {
			klog.Errorf("unexpected type: %T", conn.RemoteAddr())
		}
		protocol := "UNKNOWN"
		if remoteAddr.IP.To4() != nil {
			protocol = "TCP4"
		} else if remoteAddr.IP.To16() != nil {
			protocol = "TCP6"
		}
		proxyProtocolHeader := fmt.Sprintf("PROXY %s %s %s %d %d\r\n", protocol, remoteAddr.IP.String(), localAddr.IP.String(), remoteAddr.Port, localAddr.Port)
		klog.V(4).InfoS("Writing Proxy Protocol", "header", proxyProtocolHeader)
		_, err = fmt.Fprint(clientConn, proxyProtocolHeader)
	}
	if err != nil {
		klog.ErrorS(err, "Error writing Proxy Protocol header")
		clientConn.Close()
	} else {
		_, err = clientConn.Write(data[:length])
		if err != nil {
			klog.Errorf("Error writing the first 4k of proxy data: %v", err)
			clientConn.Close()
		}
	}

	pipe(clientConn, conn)
}

func pipe(client, server net.Conn) {
	doCopy := func(s, c net.Conn, cancel chan<- bool) {
		//nolint:errcheck // No need to catch these errors
		io.Copy(s, c)
		cancel <- true
	}

	cancel := make(chan bool, 2)

	go doCopy(server, client, cancel)
	go doCopy(client, server, cancel)

	<-cancel
}
