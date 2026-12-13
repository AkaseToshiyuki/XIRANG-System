// The managed backend starts one unprivileged supervisor per reservation.
// Open MPI owns PMIx, collective startup and process failure propagation. Its
// remote launcher is restricted to the other members of this allocation.
package mpiadapter

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	manager  = "/usr/bin/mpirun.openmpi"
	daemon   = "/usr/bin/orted"
	KeyEnv   = "XIRANG_MPI_BOOTSTRAP"
	localEnv = "XIRANG_MPI_LOCAL"
)

// Managed is also called by the agent to decide how many supervisors to start.
// An explicit site backend always takes precedence over the bundled one.
func Managed(vendor string) bool {
	return (vendor == "openmpi" || vendor == "mpich") && os.Getenv("XIRANG_MPI_"+strings.ToUpper(vendor)+"_BACKEND") == ""
}

func checkManager(vendor string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	for _, p := range []string{daemon, manager} {
		s, err := os.Stat(p)
		if err != nil || !s.Mode().IsRegular() || s.Mode()&0111 == 0 || s.Mode()&0022 != 0 {
			return fmt.Errorf("managed Open MPI runtime unavailable: %s", p)
		}
	}
	out, err := exec.CommandContext(ctx, manager, "--version").Output()
	if err != nil || !strings.Contains(string(out), "(OpenRTE) 4.") {
		return errors.New("managed launcher requires Open MPI 4 with ORTE")
	}
	if vendor == "mpich" {
		// Hydra alone cannot launch PMIx-only builds. Other MPICH configurations
		// need a site adapter rather than silently running independent singletons.
		out, err = exec.CommandContext(ctx, "/usr/bin/mpichversion").Output()
		if err != nil || !strings.Contains(string(out), "--with-pmix=/") || !strings.Contains(string(out), "ch4:ucx") {
			return errors.New("managed MPICH requires a PMIx/UCX build")
		}
	}
	return nil
}

type nodeLaunch struct {
	Manifest  allocationManifest
	Directory string
	Argv      []string
}

func launchManaged(args []string) error {
	if args[3] != "0" {
		return errors.New("one MPI manager is required per node")
	}
	data, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	var n nodeLaunch
	m := &n.Manifest
	if err = json.Unmarshal(data, m); err != nil {
		return err
	}
	if len(m.Hosts) == 0 || int(m.NodeRank) >= len(m.Hosts) {
		return errors.New("invalid MPI membership")
	}
	n.Directory, err = os.Getwd()
	if err != nil {
		return err
	}
	n.Argv = args[5:]
	cfg, err := json.Marshal(n)
	if err != nil {
		return err
	}
	if len(cfg) > 120<<10 {
		return errors.New("MPI invocation exceeds local environment limit")
	}
	if err = os.Setenv(localEnv, string(cfg)); err != nil {
		return err
	}
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(k, "OMPI_") || strings.HasPrefix(k, "PRTE_") || strings.HasPrefix(k, "PMIX_") || strings.HasPrefix(k, "PMI_") || strings.HasPrefix(k, "OPAL_") {
			os.Unsetenv(k)
		}
	}
	tmp, err := os.MkdirTemp(filepath.Dir(args[1]), "mpi-")
	if err != nil {
		return err
	}
	os.Setenv("TMPDIR", tmp)
	os.Setenv("HOME", tmp)
	os.Setenv("SHELL", "/bin/bash")
	os.Setenv("HWLOC_COMPONENTS", "-opencl,-gl,-cuda,-nvml")
	os.Setenv("OMPI_MCA_orte_tmpdir_base", tmp)
	os.Setenv("OMPI_MCA_orte_forward_job_control", "1")
	var hosts []string
	seen := map[string]bool{}
	for i, h := range m.Hosts {
		addr, err := netip.ParseAddr(h.Address)
		if len(m.Hosts) == 1 {
			addr = netip.MustParseAddr("127.0.0.1")
		} else if err != nil || !addr.Is4() || addr.IsLoopback() || !addr.IsGlobalUnicast() {
			return errors.New("MPI requires a verified IPv4 path for every host")
		}
		if seen[addr.String()] || h.Slots != int32(m.RankCount) {
			return errors.New("MPI requires unique host addresses and uniform ranks per node")
		}
		seen[addr.String()] = true
		if i == int(m.NodeRank) && len(m.Hosts) > 1 {
			if m.NetworkInterface == "" || m.PrimaryAddress != addr.String() {
				return errors.New("missing MPI network selection")
			}
			iface, err := net.InterfaceByName(m.NetworkInterface)
			if err != nil {
				return err
			}
			ips, err := iface.Addrs()
			if err != nil {
				return err
			}
			found := false
			for _, ip := range ips {
				if strings.Split(ip.String(), "/")[0] == m.PrimaryAddress {
					found = true
				}
			}
			if !found {
				return errors.New("MPI interface address changed before release")
			}
			os.Setenv("OMPI_MCA_oob_tcp_if_include", m.NetworkInterface)
			os.Setenv("OMPI_MCA_btl_tcp_if_include", m.NetworkInterface)
		}
		hosts = append(hosts, fmt.Sprintf("%s:%d", addr, h.Slots))
	}
	if m.NodeRank != 0 {
		return receiveDaemon(*m)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// ORTE forks the registered helper instead of opening SSH connections. Each
	// daemon and every application process stays in its local assignment cgroup.
	argv := []string{filepath.Base(manager), "--mca", "plm_rsh_agent", exe + " --xirang-rsh", "--mca", "plm_rsh_assume_same_shell", "1", "--mca", "plm_rsh_no_tree_spawn", "1", "--mca", "orte_keep_fqdn_hostnames", "1", "--mca", "btl", "self,vader,tcp", "--mca", "pml", "ob1", "--host", strings.Join(hosts, ","), "--map-by", "slot", "--bind-to", "none", "--oversubscribe", "-np", fmt.Sprint(m.WorldSize), "--wdir", "/", exe, "--xirang-rank"}
	return syscall.Exec(manager, argv, os.Environ())
}

// One deterministic, self-signed identity scoped to this attempt. The private
// seed arrives only through the controller's authenticated assignment channel.
// No long-lived host keys, global listeners, SSH credentials or shell commands.
func bootstrap() (*tls.Config, int, error) {
	key, err := hex.DecodeString(os.Getenv(KeyEnv))
	if err != nil || len(key) != ed25519.SeedSize {
		return nil, 0, errors.New("missing MPI bootstrap identity")
	}
	priv := ed25519.NewKeyFromSeed(key)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"allocation.invalid"}, NotBefore: time.Unix(0, 0), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, priv.Public(), priv)
	if err != nil {
		return nil, 0, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, 0, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}, RootCAs: pool, ClientCAs: pool, ServerName: "allocation.invalid", ClientAuth: tls.RequireAndVerifyClientCert}, 18000 + int(binary.BigEndian.Uint16(der[len(der)-2:]))%14000, nil
}

func sendDaemon(m allocationManifest, args []string) error {
	if m.NodeRank != 0 || len(args) < 3 || strings.TrimSpace(args[1]) != "orted" {
		return errors.New("invalid ORTE remote launch")
	}
	found := false
	for i, h := range m.Hosts {
		if i > 0 && h.Address == args[0] {
			found = true
		}
	}
	if !found {
		return errors.New("ORTE target outside allocation")
	}
	cfg, port, err := bootstrap()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(45 * time.Second)
	dial := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(m.PrimaryAddress)}}}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var conn net.Conn
	for {
		conn, err = dial.DialContext(ctx, "tcp4", net.JoinHostPort(args[0], strconv.Itoa(port)))
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return fmt.Errorf("connect to MPI member: %w", err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	defer conn.Close()
	conn.SetDeadline(deadline)
	if err = json.NewEncoder(conn).Encode(args[2:]); err != nil {
		return err
	}
	var ok bool
	if err = json.NewDecoder(conn).Decode(&ok); err != nil || !ok {
		return errors.New("remote MPI member rejected daemon")
	}
	return nil
}

// Only accept ORTE's structured MCA triples. Never evaluate the quoted argv
// as a shell command. The executable is a fixed, system-owned absolute path.
func daemonArgs(args []string, leader string) ([]string, error) {
	out := []string{daemon}
	if len(args) > 0 && args[0] == "--daemonize" {
		args = args[1:]
	}
	valid := false
	for len(args) > 0 {
		if len(args) < 3 || (args[0] != "-mca" && args[0] != "--mca") {
			return nil, errors.New("invalid ORTE options")
		}
		k, v := args[1], strings.Trim(args[2], `"`)
		args = args[3:]
		switch k {
		case "ess", "ess_base_jobid", "ess_base_vpid", "ess_base_num_procs", "orte_node_regex", "plm_rsh_assume_same_shell", "plm_rsh_no_tree_spawn", "orte_keep_fqdn_hostnames", "plm", "plm_rsh_agent", "rmaps_base_mapping_policy", "hwloc_base_binding_policy", "pmix", "btl", "pml", "rmaps_base_oversubscribe":
		case "oob_tcp_if_include", "btl_tcp_if_include", "orte_tmpdir_base", "orte_forward_job_control":
			continue
		case "orte_hnp_uri":
			_, uri, _ := strings.Cut(v, ";")
			if !strings.HasPrefix(uri, "tcp://"+leader+":") {
				return nil, errors.New("unexpected MPI head address")
			}
			valid = true
		default:
			return nil, fmt.Errorf("unsupported ORTE option %q", k)
		}
		if v == "" || strings.ContainsAny(v, "\x00\r\n") {
			return nil, errors.New("invalid ORTE value")
		}
		out = append(out, "-mca", k, v)
	}
	if !valid {
		return nil, errors.New("missing MPI head address")
	}
	return out, nil
}

func receiveDaemon(m allocationManifest) error {
	cfg, port, err := bootstrap()
	if err != nil {
		return err
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(m.PrimaryAddress), Port: port})
	if err != nil {
		return err
	}
	defer listener.Close()
	listener.SetDeadline(time.Now().Add(55 * time.Second))
	for {
		raw, err := listener.AcceptTCP()
		if err != nil {
			return err
		}
		if !raw.RemoteAddr().(*net.TCPAddr).IP.Equal(net.ParseIP(m.Hosts[0].Address)) {
			raw.Close()
			continue
		}
		c := tls.Server(raw, cfg)
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if c.Handshake() != nil {
			c.Close()
			continue
		}
		var args []string
		if err = json.NewDecoder(io.LimitReader(c, 64<<10)).Decode(&args); err != nil {
			c.Close()
			return err
		}
		argv, err := daemonArgs(args, m.Hosts[0].Address)
		if err != nil {
			c.Close()
			return err
		}
		err = json.NewEncoder(c).Encode(true)
		c.Close()
		if err != nil {
			return err
		}
		listener.Close()
		os.Unsetenv(KeyEnv)
		return syscall.Exec(daemon, argv, os.Environ())
	}
}

func helper(args []string) error {
	var n nodeLaunch
	if err := json.Unmarshal([]byte(os.Getenv(localEnv)), &n); err != nil {
		return fmt.Errorf("missing local MPI context: %w", err)
	}
	if args[0] == "--xirang-rsh" {
		return sendDaemon(n.Manifest, args[1:])
	}
	m := n.Manifest
	rank, err := strconv.Atoi(os.Getenv("OMPI_COMM_WORLD_RANK"))
	local, localErr := strconv.Atoi(os.Getenv("OMPI_COMM_WORLD_LOCAL_RANK"))
	if err != nil || localErr != nil || local < 0 || local >= int(m.RankCount) || rank != int(m.RankStart)+local || os.Getenv("OMPI_COMM_WORLD_SIZE") != fmt.Sprint(m.WorldSize) || len(n.Argv) == 0 {
		return errors.New("MPI rank does not match reservation")
	}
	if err = os.Chdir(n.Directory); err != nil {
		return err
	}
	os.Unsetenv(KeyEnv)
	os.Unsetenv(localEnv)
	os.Setenv("XIRANG_RANK", strconv.Itoa(rank))
	os.Setenv("XIRANG_LOCAL_RANK", strconv.Itoa(local))
	os.Setenv("XIRANG_NODE_RANK", fmt.Sprint(m.NodeRank))
	if m.NetworkInterface != "" {
		os.Setenv("OMPI_MCA_btl_tcp_if_include", m.NetworkInterface)
		os.Setenv("UCX_NET_DEVICES", m.NetworkInterface)
		os.Setenv("UCX_TLS", "tcp,sm,self")
	}
	if m.Launcher == "mpich" {
		os.Setenv("MPI_LOCALNRANKS", fmt.Sprint(m.RankCount))
		os.Setenv("MPI_LOCALRANKID", strconv.Itoa(local))
	}
	runtime.LockOSThread()
	if err = BindRank(local, int(m.RankCount)); err != nil {
		return err
	}
	return syscall.Exec(n.Argv[0], n.Argv, os.Environ())
}

func BindRank(local, count int) error {
	if local < 0 || local >= count {
		return errors.New("rank out of range")
	}
	var allowed, chosen unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		return err
	}
	total := allowed.Count()
	if total == 0 {
		return errors.New("empty CPU affinity")
	}
	start, end := local*total/count, (local+1)*total/count
	if end == start {
		end++
	}
	for i, j := 0, 0; j < total; i++ {
		if allowed.IsSet(i) {
			if j >= start && j < end {
				chosen.Set(i)
			}
			j++
		}
	}
	if err := unix.SchedSetaffinity(0, &chosen); err != nil {
		return err
	}
	if os.Getenv("OMP_NUM_THREADS") == "" {
		os.Setenv("OMP_NUM_THREADS", strconv.Itoa(chosen.Count()))
	}
	for _, name := range []string{"CUDA_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES"} {
		if list := os.Getenv(name); list != "" && list != "-1" {
			parts := strings.Split(list, ",")
			a, b := local*len(parts)/count, (local+1)*len(parts)/count
			if a == b {
				b++
			}
			os.Setenv(name, strings.Join(parts[a:b], ","))
		}
	}
	return nil
}
