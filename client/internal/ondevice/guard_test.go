package ondevice

import (
	"bufio"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// This test binary plays three parts: the test, a Botless that crashes and the
// program it leaves behind, which keeps a connection open to show it is alive.
func TestMain(m *testing.M) {
	addr := os.Getenv("GUARD_ADDR")
	switch os.Getenv("GUARD_PART") {
	case "botless":
		cmd := exec.Command(os.Args[0], "one argument", "$HOME")
		cmd.Env = append(os.Environ(), "GUARD_PART=program")
		stop, err := launch(cmd)
		if err != nil {
			panic(err)
		}
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) == "stop" {
			stop()
			_ = cmd.Wait()
			os.Exit(0)
		}
		os.Exit(3) // no cleanup, like a crash
	case "program":
		c, err := net.Dial("tcp", addr)
		if err != nil {
			panic(err)
		}
		_, _ = c.Write([]byte(strings.Join(os.Args[1:], "|") + "\n"))
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProgramsDoNotOutliveBotless(t *testing.T) {
	for _, how := range []string{"stop", "crash"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Second))
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "GUARD_PART=botless", "GUARD_ADDR="+l.Addr().String())
		in, _ := cmd.StdinPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		c, err := l.Accept()
		if err != nil {
			t.Fatal(how, err)
		}
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		r := bufio.NewReader(c)
		if s, _ := r.ReadString('\n'); s != "one argument|$HOME\n" {
			t.Errorf("arguments: %q", s)
		}
		_, _ = io.WriteString(in, how+"\n")
		_ = cmd.Wait()
		if _, err := r.ReadByte(); err == nil || os.IsTimeout(err) {
			t.Errorf("%s: the program is still running: %v", how, err)
		}
	}
}
