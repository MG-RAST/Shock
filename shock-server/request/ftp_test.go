package request

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// fakeFTP is a minimal anonymous FTP server for tests. Like real servers it
// starts in ASCII mode and converts LF to CRLF until the client sends TYPE I.
type fakeFTP struct {
	ln       net.Listener
	files    map[string][]byte
	noEPSV   bool   // answer EPSV with 502 to force PASV
	pasvIP   string // IP announced in PASV replies (comma separated)
	truncate bool   // send half the file, then 426
	stall    bool   // send half the file, then keep the data connection open
	noShut   bool   // send the file, but never confirm the transfer
}

func newFakeFTP(t *testing.T, files map[string][]byte) *fakeFTP {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFTP{ln: ln, files: files, pasvIP: "127,0,0,1"}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeFTP) url(path string) string { return "ftp://" + f.ln.Addr().String() + path }

func (f *fakeFTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	reply := func(format string, a ...interface{}) { fmt.Fprintf(c, format+"\r\n", a...) }
	binary := false
	var data net.Listener
	reply("220 fake ftp")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch strings.ToUpper(cmd) {
		case "USER":
			reply("331 password please")
		case "PASS":
			reply("230 logged in")
		case "TYPE":
			binary = arg == "I"
			reply("200 type set")
		case "EPSV", "PASV":
			if cmd == "EPSV" && f.noEPSV {
				reply("502 not implemented")
				continue
			}
			if data, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
				reply("425 no data port")
				continue
			}
			port := data.Addr().(*net.TCPAddr).Port
			if cmd == "EPSV" {
				reply("229 Entering Extended Passive Mode (|||%d|)", port)
			} else {
				reply("227 Entering Passive Mode (%s,%d,%d)", f.pasvIP, port/256, port%256)
			}
		case "RETR":
			content, ok := f.files[arg]
			if !ok || data == nil {
				reply("550 not found")
				continue
			}
			reply("150 opening data connection")
			dc, err := data.Accept()
			data.Close()
			data = nil
			if err != nil {
				reply("425 data connection failed")
				continue
			}
			if !binary {
				content = bytes.ReplaceAll(content, []byte("\n"), []byte("\r\n"))
			}
			if f.stall {
				dc.Write(content[:len(content)/2])
				r.ReadString('\n') // until the client sends QUIT or hangs up
				dc.Close()
				return
			}
			if f.noShut {
				dc.Write(content)
				dc.Close()
				continue
			}
			if f.truncate {
				dc.Write(content[:len(content)/2])
				dc.Close()
				reply("426 connection closed; transfer aborted")
				continue
			}
			dc.Write(content)
			dc.Close()
			reply("226 transfer complete")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not implemented")
		}
	}
}

func readAllAndClose(body io.ReadCloser) ([]byte, error) {
	b, err := io.ReadAll(body)
	if cerr := body.Close(); err == nil {
		err = cerr
	}
	return b, err
}

func TestFetchFTP(t *testing.T) {
	binaryData := []byte("line1\nline2\r\n\x00\xff\n\n\rend")
	files := map[string][]byte{"/data/file.bin": binaryData}

	orig := conf.UPLOAD_FTP
	t.Cleanup(func() { conf.UPLOAD_FTP = orig })

	t.Run("disabled by default", func(t *testing.T) {
		conf.UPLOAD_FTP = false
		srv := newFakeFTP(t, files)
		_, _, err := fetchFileStream(context.Background(), srv.url("/data/file.bin"))
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "disabled")
		}
	})

	conf.UPLOAD_FTP = true

	t.Run("binary file arrives byte-identical", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		name, body, err := fetchFileStream(context.Background(), srv.url("/data/file.bin"))
		if !assert.NoError(t, err) {
			return
		}
		got, err := readAllAndClose(body)
		assert.NoError(t, err)
		assert.Equal(t, "file.bin", name)
		assert.Equal(t, binaryData, got)
	})

	t.Run("truncated transfer is reported on close", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		srv.truncate = true
		_, body, err := fetchFileStream(context.Background(), srv.url("/data/file.bin"))
		if !assert.NoError(t, err) {
			return
		}
		_, err = readAllAndClose(body)
		assert.Error(t, err)
	})

	t.Run("cancelling the context ends a stalled transfer", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		srv.stall = true
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, body, err := fetchFileStream(ctx, srv.url("/data/file.bin"))
		if !assert.NoError(t, err) {
			return
		}
		time.AfterFunc(100*time.Millisecond, cancel)
		done := make(chan error, 1)
		go func() { _, err := readAllAndClose(body); done <- err }()
		select {
		case err := <-done:
			assert.Error(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("read did not return after the context was cancelled")
		}
	})

	t.Run("missing transfer confirmation times out on close", func(t *testing.T) {
		origShut := ftpShutTimeout
		ftpShutTimeout = 200 * time.Millisecond
		defer func() { ftpShutTimeout = origShut }()
		srv := newFakeFTP(t, files)
		srv.noShut = true
		_, body, err := fetchFileStream(context.Background(), srv.url("/data/file.bin"))
		if !assert.NoError(t, err) {
			return
		}
		done := make(chan error, 1)
		go func() { _, err := readAllAndClose(body); done <- err }()
		select {
		case err := <-done:
			assert.Error(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("close did not return without a transfer confirmation")
		}
	})

	t.Run("PASV address is ignored", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		srv.noEPSV = true
		srv.pasvIP = "10,255,255,1" // must not be dialed; data goes to the control host
		_, body, err := fetchFileStream(context.Background(), srv.url("/data/file.bin"))
		if !assert.NoError(t, err) {
			return
		}
		got, err := readAllAndClose(body)
		assert.NoError(t, err)
		assert.Equal(t, binaryData, got)
	})

	t.Run("CRLF in path is rejected", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		_, _, err := fetchFileStream(context.Background(), srv.url("/data/file.bin%0d%0aDELE%20x"))
		assert.Error(t, err)
	})

	t.Run("missing file", func(t *testing.T) {
		srv := newFakeFTP(t, files)
		_, _, err := fetchFileStream(context.Background(), srv.url("/nope"))
		assert.Error(t, err)
	})
}
