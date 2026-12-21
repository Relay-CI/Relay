// Responds to a four-byte ping on both TCP and UDP. No HTTP server.
package main

import (
	"io"
	"log"
	"net"
	"os"
	"time"
)

func main() {
	addr := net.JoinHostPort(os.Getenv("BIND_ADDR"), os.Getenv("PORT"))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		var buf [5]byte
		for {
			n, peer, err := udp.ReadFrom(buf[:])
			if err != nil {
				log.Fatal(err)
			}
			if string(buf[:n]) == "ping" {
				udp.WriteTo([]byte("pong"), peer)
			}
		}
	}()
	log.Println("listening on TCP and UDP", addr)
	for {
		c, err := listener.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func(conn net.Conn) {
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			var buf [4]byte
			if _, err := io.ReadFull(conn, buf[:]); err == nil && string(buf[:]) == "ping" {
				conn.Write([]byte("pong"))
			}
		}(c)
	}
}
