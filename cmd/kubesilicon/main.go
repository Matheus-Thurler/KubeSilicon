// kubesilicon: client for SiliconVMs. Talks to the cluster through kubectl and to the VM through
// the local console socket and ssh.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/Matheus-Thurler/kubesilicon/internal/unixsock"
)

const usage = `usage: kubesilicon [-context C] [-n NAMESPACE] <command> NAME [args]

  start NAME               set spec.running=true
  stop NAME                set spec.running=false (shuts the guest down, keeps the disk)
  restart NAME             stop, wait until stopped, start
  ip NAME                  print the VM IP
  ssh NAME [-- ssh args]   ssh to the VM (default user ubuntu, see -l)
  console NAME             serial console, leave with Ctrl-]
  logs NAME                print the log of a SiliconJob (default namespace: the one of the context)

flags:
`

func main() {
	kctx := flag.String("context", os.Getenv("KUBESILICON_CONTEXT"), "kubeconfig context (or $KUBESILICON_CONTEXT, required)")
	ns := flag.String("n", "", "namespace (default: the one of the context)")
	user := flag.String("l", "ubuntu", "ssh user")
	root := flag.String("root", filepath.Join(os.Getenv("HOME"), ".kubesilicon"), "state directory of kubesilicond")
	version := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage); flag.PrintDefaults() }
	flag.Parse()
	if *version {
		bi, _ := debug.ReadBuildInfo() // go build stamps the git tag or commit
		fmt.Println(bi.Main.Version)
		return
	}
	args := flag.Args()
	if len(args) < 2 || *kctx == "" {
		flag.Usage()
		os.Exit(2)
	}
	cmd, name, rest := args[0], args[1], args[2:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}

	if cmd == "logs" {
		n := *ns
		if n == "" {
			var err error
			n, err = contextNamespace(*kctx)
			fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(*root, "jobs", n+"_"+name, "job.log"))
		fatal(err)
		os.Stdout.Write(b)
		return
	}
	switch cmd {
	case "start":
		fatal(start(*kctx, *ns, name))
		return
	case "stop":
		fatal(setRunning(*kctx, *ns, name, false))
		return
	case "restart":
		fatal(restart(*kctx, *ns, name))
		return
	}
	namespace, ip, err := lookup(*kctx, *ns, name)
	if err != nil {
		fatal(err)
	}
	switch cmd {
	case "ip":
		if ip == "" {
			fatal(fmt.Errorf("%s/%s has no IP yet", namespace, name))
		}
		fmt.Println(ip)
	case "ssh":
		if ip == "" {
			fatal(fmt.Errorf("%s/%s has no IP yet", namespace, name))
		}
		bin, err := exec.LookPath("ssh")
		if err != nil {
			fatal(err)
		}
		// VM IPs get reused, so host keys would only produce noise on a local lab.
		argv := append([]string{"ssh", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=10", *user + "@" + ip}, rest...)
		fatal(syscall.Exec(bin, argv, os.Environ()))
	case "console":
		fatal(console(filepath.Join(*root, "vms", namespace+"_"+name, "console.sock")))
	default:
		flag.Usage()
		os.Exit(2)
	}
}

// start also brings back a VM that is down with spec.running still true (the guest shut itself
// down, or it crashed): that takes a stop first.
func start(kctx, ns, name string) error {
	out, err := get(kctx, ns, name, `{.spec.running} {.status.phase}`)
	if err != nil {
		return err
	}
	if out == "true Stopped" {
		return restart(kctx, ns, name)
	}
	return setRunning(kctx, ns, name, true)
}

// restart waits until the daemon has seen the stop before starting again, or it could miss it.
func restart(kctx, ns, name string) error {
	if err := setRunning(kctx, ns, name, false); err != nil {
		return err
	}
	if err := kubectl(kctx, ns, "wait", "--for=jsonpath={.status.conditions[0].reason}=Halted", "--timeout=90s", "siliconvm/"+name); err != nil {
		return err
	}
	return setRunning(kctx, ns, name, true)
}

func setRunning(kctx, ns, name string, on bool) error {
	return kubectl(kctx, ns, "patch", "siliconvm", name, "--type=merge", "-p", fmt.Sprintf(`{"spec":{"running":%t}}`, on))
}

// kubectl runs a kubectl command in the context (and namespace, if given), showing its output.
func kubectl(kctx, ns string, args ...string) error {
	pre := []string{"--context", kctx}
	if ns != "" {
		pre = append(pre, "-n", ns)
	}
	c := exec.Command("kubectl", append(pre, args...)...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

// lookup reads namespace and status.ip with kubectl, so kubeconfig handling stays in one place.
func lookup(kctx, ns, name string) (namespace, ip string, err error) {
	out, err := get(kctx, ns, name, `{.metadata.namespace}{"\t"}{.status.ip}`)
	namespace, ip, _ = strings.Cut(out, "\t")
	return namespace, ip, err
}

// get reads fields of a SiliconVM.
func get(kctx, ns, name, jsonpath string) (string, error) {
	args := []string{"--context", kctx}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	args = append(args, "get", "siliconvm", name, "-o", "jsonpath="+jsonpath)
	out, err := exec.Command("kubectl", args...).Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return "", fmt.Errorf("kubectl: %s", strings.TrimSpace(string(ee.Stderr)))
	}
	return string(out), err
}

// contextNamespace returns the namespace of the kubeconfig context, "default" when it has none, as kubectl does.
func contextNamespace(kctx string) (string, error) {
	out, err := exec.Command("kubectl", "--context", kctx, "config", "view", "--minify", "-o", "jsonpath={..namespace}").Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return "", fmt.Errorf("kubectl: %s", strings.TrimSpace(string(ee.Stderr)))
	}
	if err != nil {
		return "", err
	}
	if ns := strings.TrimSpace(string(out)); ns != "" {
		return ns, nil
	}
	return "default", nil
}

// console attaches the terminal to the VM serial socket. Ctrl-] leaves; stdin EOF leaves too.
func console(sock string) error {
	c, err := unixsock.Dial(sock)
	if err != nil {
		return fmt.Errorf("console: %v (is the VM running?)", err)
	}
	defer c.Close()
	if saved, err := stty("-g"); err == nil { // only when stdin is a terminal
		defer stty(saved)
		stty("raw", "-echo")
		fmt.Fprint(os.Stderr, "connected, Ctrl-] to leave\r\n")
	}
	done := make(chan struct{})
	go func() { io.Copy(os.Stdout, c); close(done) }()
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := os.Stdin.Read(buf)
			if i := strings.IndexByte(string(buf[:n]), 0x1d); i >= 0 {
				c.Write(buf[:i])
				break
			}
			c.Write(buf[:n])
			if err != nil {
				break
			}
		}
		c.Close()
	}()
	<-done
	return nil
}

func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubesilicon:", err)
		os.Exit(1)
	}
}
