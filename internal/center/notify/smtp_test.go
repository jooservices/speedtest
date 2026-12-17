package notify

import (
	"bufio"
	"io"
	"net"
	"strings"
	"time"
)

func smtpFixture(listener net.Listener, fail string, done chan<- string) {
	conn, err := listener.Accept()
	if err != nil {
		done <- ""
		return
	}
	smtpConversation(conn, fail, done)
}

func smtpConversation(conn net.Conn, fail string, done chan<- string) {
	var body strings.Builder
	defer func() {
		_ = conn.Close()
		done <- body.String()
	}()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if fail == "greeting" {
		_, _ = io.WriteString(conn, "500 unavailable\r\n")
		return
	}
	_, _ = io.WriteString(conn, "220 fixture\r\n")
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		_, _ = io.WriteString(conn, smtpReply(command, fail))
		if command == "QUIT" {
			return
		}
		if command == "DATA" && fail != "data" {
			if fail == "write" || !receiveSMTPBody(reader, &body) {
				return
			}
			if fail == "body" {
				_, _ = io.WriteString(conn, "500 body failed\r\n")
			} else {
				_, _ = io.WriteString(conn, "250 accepted\r\n")
			}
		}
	}
}

func smtpReply(command, fail string) string {
	switch command {
	case "EHLO":
		if fail == "tls" {
			return "250-fixture\r\n250 STARTTLS\r\n"
		}
		return "250-fixture\r\n250 AUTH PLAIN\r\n"
	case "AUTH", "STARTTLS":
		return "500 rejected\r\n"
	case "MAIL", "RCPT", "DATA", "QUIT":
		if strings.EqualFold(command, fail) {
			return "500 rejected\r\n"
		}
		if command == "DATA" {
			return "354 send\r\n"
		}
		if command == "QUIT" {
			return "221 bye\r\n"
		}
	}
	return "250 ok\r\n"
}

func receiveSMTPBody(reader *bufio.Reader, body *strings.Builder) bool {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		if line == ".\r\n" {
			return true
		}
		body.WriteString(line)
	}
}
