package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/conf"
	"github.com/scottlaird/videoencoder/internal/cluster/enroll"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
)

const clusterUsage = `Usage:
  videoencoder cluster init --addr NAME[,NAME...] [--port 8443] [--reissue]
  videoencoder cluster enroll [--role worker|client] [--name NAME] [--ssh CMD] HOST
  videoencoder cluster list
  videoencoder cluster remove [--role worker|client] NAME

init makes the cluster's CA and the master's certificate on this host, which
becomes the master, plus a client certificate so this host can use the CLI.
--reissue keeps the CA and only re-issues the master's certificate, for a
new address or a moved master.

enroll adds HOST over one ssh connection: it runs "videoencoder cluster join"
there, which makes the host's key and asks for a certificate, and saves the
signed certificate, the CA and the master's address. The host's key never
leaves it. ssh is run as given by --ssh, so whatever keys or agent it
normally uses apply.

remove revokes every certificate issued to NAME; the master refuses it from
then on.
`

// runCluster runs "videoencoder cluster ...".
func runCluster(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, clusterUsage)
		return nil
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("videoencoder cluster "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, clusterUsage) }
	dir := fs.String("dir", pki.DefaultDir(), "cluster directory: keys, certificates and the registry")
	confDir := fs.String("conf", conf.Dir(), "directory for master.yaml, worker.yaml and client.yaml")

	switch sub {
	case "init":
		addrs := fs.String("addr", "", "comma-separated DNS names and IPs workers will use to reach this host; the first goes in master.yaml")
		port := fs.String("port", conf.DefaultPort, "API port")
		reissue := fs.Bool("reissue", false, "keep the CA; re-issue only the master's certificate")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return clusterInit(*dir, *confDir, *addrs, *port, *reissue, stdout)
	case "enroll":
		role := fs.String("role", pki.RoleWorker, "worker or client")
		name := fs.String("name", "", "the host's name in the cluster (default: HOST without user@ or domain)")
		ssh := fs.String("ssh", "ssh", "ssh command and options, split on spaces")
		remote := fs.String("remote", "videoencoder", "the videoencoder binary on HOST")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("enroll: want one HOST")
		}
		return clusterEnroll(ctx, *dir, *confDir, fs.Arg(0), *role, *name, strings.Fields(*ssh), *remote, stdout, stderr)
	case "join":
		stdio := fs.Bool("stdio", false, "speak the enrollment protocol on stdin and stdout (run by enroll)")
		role := fs.String("role", pki.RoleWorker, "worker or client")
		name := fs.String("name", "", "the name the master enrolls this host as")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if !*stdio {
			return errors.New(`join is run by "videoencoder cluster enroll" on the master, over ssh; run that instead`)
		}
		return enroll.Join(*dir, *confDir, *role, *name, stdin, stdout)
	case "list":
		if err := fs.Parse(args); err != nil {
			return err
		}
		return clusterList(*dir, stdout)
	case "remove":
		role := fs.String("role", pki.RoleWorker, "worker or client")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("remove: want one NAME")
		}
		return clusterRemove(*dir, pki.Identity{Role: *role, Name: fs.Arg(0)}, stdout)
	}
	return fmt.Errorf("cluster: no command %q; see videoencoder cluster help", sub)
}

func clusterInit(dir, confDir, addrList, port string, reissue bool, stdout io.Writer) error {
	var dns []string
	var ips []net.IP
	for _, a := range strings.Split(addrList, ",") {
		a = strings.TrimSpace(a)
		switch {
		case a == "":
		case net.ParseIP(a) != nil:
			ips = append(ips, net.ParseIP(a))
		default:
			dns = append(dns, a)
		}
	}
	if len(dns)+len(ips) == 0 {
		return errors.New("init: --addr needs at least one name or IP")
	}
	first := strings.TrimSpace(strings.Split(addrList, ",")[0])

	var ca *pki.CA
	var err error
	now := time.Now()
	if reissue {
		if ca, err = pki.LoadCA(dir); err != nil {
			return fmt.Errorf("init --reissue: %w", err)
		}
	} else {
		if conf.Exists(filepath.Join(dir, pki.CAKeyFile)) {
			return fmt.Errorf("init: %s already has a CA; use --reissue to re-issue the master's certificate, or remove the directory to start over (every host would need enrolling again)", dir)
		}
		if ca, err = pki.NewCA(now); err != nil {
			return err
		}
		if err := pki.SaveCA(dir, ca); err != nil {
			return err
		}
	}
	reg, err := pki.LoadRegistry(filepath.Join(dir, pki.RegistryFile))
	if err != nil {
		return err
	}
	serverKey, err := pki.LoadOrMakeKey(filepath.Join(dir, pki.ServerKeyFile))
	if err != nil {
		return err
	}
	cert, err := ca.Sign(pki.Issue{ID: pki.Identity{Role: pki.RoleMaster}, Public: serverKey.Public(), DNS: dns, IPs: ips}, now)
	if err != nil {
		return err
	}
	if err := reg.Add(cert, enroll.Facts()); err != nil {
		return err
	}
	if err := pki.WriteFile(filepath.Join(dir, pki.ServerCert), pki.EncodeCert(cert), 0o644); err != nil {
		return err
	}
	addr := "https://" + net.JoinHostPort(first, port)
	fmt.Fprintf(stdout, "Master certificate for %s, valid until %s.\n", strings.Join(append(dns, ipStrings(ips)...), ", "), cert.NotAfter.Format(time.DateOnly))

	masterPath := filepath.Join(confDir, conf.MasterFile)
	if !conf.Exists(masterPath) {
		content := fmt.Sprintf("# Written by videoencoder cluster init.\naddress: %s\nlisten: \":%s\"\n# status: {listen: \":8480\"}   # read-only status page; \"\" turns it off\n", addr, port)
		if err := pki.WriteFile(masterPath, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Wrote %s.\n", masterPath)
	} else if reissue {
		fmt.Fprintf(stdout, "Left %s as it is; check its address is one of the new certificate's.\n", masterPath)
	}
	if reissue {
		return nil
	}

	// A client certificate, so the CLI works here like anywhere else.
	host, _ := os.Hostname()
	name := shortName(host)
	key, err := pki.LoadOrMakeKey(filepath.Join(dir, pki.KeyFile))
	if err != nil {
		return err
	}
	ccert, err := ca.Sign(pki.Issue{ID: pki.Identity{Role: pki.RoleClient, Name: name}, Public: key.Public()}, now)
	if err != nil {
		return err
	}
	if err := reg.Add(ccert, enroll.Facts()); err != nil {
		return err
	}
	if err := pki.WriteFile(filepath.Join(dir, pki.RoleCertFile(pki.RoleClient)), pki.EncodeCert(ccert), 0o644); err != nil {
		return err
	}
	clientPath := filepath.Join(confDir, conf.ClientFile)
	if !conf.Exists(clientPath) {
		if err := pki.WriteFile(clientPath, []byte(fmt.Sprintf("master: %s\n", addr)), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "CA and keys in %s; this host can use the CLI as client/%s.\nNext: videoencoder cluster enroll HOST, for each worker.\n", dir, name)
	return nil
}

func ipStrings(ips []net.IP) []string {
	var s []string
	for _, ip := range ips {
		s = append(s, ip.String())
	}
	return s
}

// shortName turns "user@render1.example.com" into "render1".
func shortName(host string) string {
	if _, h, ok := strings.Cut(host, "@"); ok {
		host = h
	}
	host, _, _ = strings.Cut(host, ".")
	return strings.ToLower(host)
}

func clusterEnroll(ctx context.Context, dir, confDir, host, role, name string, ssh []string, remote string, stdout, stderr io.Writer) error {
	if name == "" {
		name = shortName(host)
	}
	id := pki.Identity{Role: role, Name: name}
	if err := id.Validate(); err != nil {
		return err
	}
	ca, err := pki.LoadCA(dir)
	if err != nil {
		return fmt.Errorf("enroll: %w (run videoencoder cluster init first, on the master)", err)
	}
	reg, err := pki.LoadRegistry(filepath.Join(dir, pki.RegistryFile))
	if err != nil {
		return err
	}
	var m conf.Master
	if err := conf.Load(filepath.Join(confDir, conf.MasterFile), &m); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if _, err := conf.MasterURL(m.Address); err != nil {
		return fmt.Errorf("enroll: master.yaml: %w", err)
	}
	a := &enroll.Authority{CA: ca, Registry: reg, Master: m.Address}
	fmt.Fprintf(stdout, "Enrolling %s as %s over ssh...\n", host, id)
	req, err := a.SSH(ctx, ssh, host, remote, id, stderr)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Enrolled %s: %s\n", id, describeFacts(req.Facts))
	return nil
}

func describeFacts(f map[string]string) string {
	parts := []string{f["os"] + "/" + f["arch"], f["cpus"] + " CPUs"}
	if f["memory_gb"] != "" {
		parts = append(parts, f["memory_gb"]+" GB")
	}
	if f["ffmpeg"] != "" {
		parts = append(parts, "ffmpeg "+f["ffmpeg"])
	} else {
		parts = append(parts, "no ffmpeg found")
	}
	return strings.Join(parts, ", ")
}

func clusterList(dir string, stdout io.Writer) error {
	reg, err := pki.LoadRegistry(filepath.Join(dir, pki.RegistryFile))
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "IDENTITY\tSERIAL\tISSUED\tEXPIRES\tSTATE\tHOST")
	now := time.Now()
	for _, r := range reg.Records() {
		state := "valid"
		switch {
		case r.Revoked:
			state = "revoked"
		case now.After(r.NotAfter):
			state = "expired"
		}
		id := pki.Identity{Role: r.Role, Name: r.Name}
		fmt.Fprintf(w, "%s\t%.8s\t%s\t%s\t%s\t%s\n", id, r.Serial, r.Issued.Local().Format(time.DateOnly),
			r.NotAfter.Local().Format(time.DateOnly), state, describeFacts(r.Facts))
	}
	return w.Flush()
}

func clusterRemove(dir string, id pki.Identity, stdout io.Writer) error {
	if err := id.Validate(); err != nil {
		return err
	}
	reg, err := pki.LoadRegistry(filepath.Join(dir, pki.RegistryFile))
	if err != nil {
		return err
	}
	n, err := reg.Revoke(id)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("remove: no valid certificates for %s", id)
	}
	fmt.Fprintf(stdout, "Revoked %d certificate(s) for %s.\n", n, id)
	return nil
}
