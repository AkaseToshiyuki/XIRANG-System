package agent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"golang.org/x/sys/unix"
)

const (
	ownerExportTable  = "/var/lib/nfs/etab"
	ownerExportHeader = "# xirang-owner-export-options "
)

// etab is exportfs's effective table. Every entry for the native root must
// preserve UIDs, enforce reserved source ports, and check subtree traversal.
func verifyOwnerExport(path string) error {
	f, err := os.Open(ownerExportTable)
	if err != nil {
		return err
	}
	defer f.Close()
	return checkOwnerExport(f, path)
}

func checkOwnerExport(r io.Reader, path string) error {
	clients, err := effectiveOwnerClients(r, path)
	if err == nil && len(clients) == 0 {
		return os.ErrNotExist
	}
	return err
}

func effectiveOwnerClients(r io.Reader, path string) (map[netip.Addr]string, error) {
	clients := make(map[netip.Addr]string)
	s := bufio.NewScanner(r)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) == 0 || fields[0] != path {
			continue
		}
		if len(fields) != 2 {
			return nil, errors.New("invalid owner export entry")
		}
		host, options, err := parseOwnerClient(fields[1], true)
		if err != nil {
			return nil, err
		}
		if _, exists := clients[host]; exists {
			return nil, errors.New("duplicate effective owner export client")
		}
		clients[host] = options
	}
	return clients, s.Err()
}

func parseOwnerClient(field string, effective bool) (netip.Addr, string, error) {
	host, options, found := strings.Cut(field, "(")
	options, closed := strings.CutSuffix(options, ")")
	if !found || !closed {
		return netip.Addr{}, "", errors.New("invalid owner export options")
	}
	// In /etc/exports square brackets mean a shell wildcard, even for IPv6.
	if effective && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() {
		return netip.Addr{}, "", errors.New("owner export requires explicit node addresses")
	}
	if err := validateOwnerExportOptions(options); err != nil {
		return netip.Addr{}, "", err
	}
	return addr.Unmap(), options, nil
}

func validateOwnerExportOptions(options string) error {
	if strings.ContainsAny(options, "()#\\ \t\r\n") {
		return errors.New("invalid owner export options")
	}
	opts := strings.Split(options, ",")
	for _, forbidden := range []string{"all_squash", "no_root_squash", "insecure", "no_subtree_check", "ro"} {
		if slices.Contains(opts, forbidden) {
			return errors.New("owner export has conflicting security options")
		}
	}
	for _, required := range []string{"root_squash", "secure", "subtree_check", "rw"} {
		if !slices.Contains(opts, required) {
			return errors.New("owner export requires UID preservation, root squash, reserved ports and subtree checks")
		}
	}
	return nil
}

type ownerExportConfig struct {
	options  string
	clients  map[netip.Addr]bool
	comments []string
}

func parseOwnerConfig(contents, root, generation string) (ownerExportConfig, error) {
	return parseScopedExportConfig(contents, root, generation, true)
}

func parseScopedExportConfig(contents, root, generation string, requireMount bool) (ownerExportConfig, error) {
	cfg := ownerExportConfig{clients: make(map[netip.Addr]bool)}
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if options, ok := strings.CutPrefix(line, ownerExportHeader); ok {
			fields := strings.Fields(options)
			if len(fields) != 3 || fields[0] != root || fields[1] != generation || cfg.options != "" {
				return cfg, errors.New("invalid managed owner export template")
			}
			// The disabled export retains its policy and fsid as a comment.
			if err := validateOwnerExportOptions(fields[2]); err != nil {
				return cfg, err
			}
			cfg.options = fields[2]
			continue
		}
		entry, comment, found := strings.Cut(line, "#")
		if found {
			cfg.comments = append(cfg.comments, "#"+comment)
		}
		fields := strings.Fields(entry)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 || fields[0] != root {
			return cfg, errors.New("unexpected path or missing client in managed owner export")
		}
		for _, field := range fields[1:] {
			host, opts, err := parseOwnerClient(field, false)
			if err != nil {
				return cfg, err
			}
			if cfg.options != "" && cfg.options != opts {
				return cfg, errors.New("owner export client policies differ")
			}
			cfg.options = opts
			cfg.clients[host] = true
		}
	}
	opts := strings.Split(cfg.options, ",")
	if (requireMount && !slices.Contains(opts, "mountpoint")) || !slices.Contains(opts, "sync") || slices.Contains(opts, "async") || ownerExportFSID(cfg.options) == "" {
		return cfg, errors.New("managed owner export requires an explicit fsid, sync and mountpoint")
	}
	return cfg, nil
}

func ownerExportFSID(opts string) string {
	var id string
	for opt := range strings.SplitSeq(opts, ",") {
		if value, found := strings.CutPrefix(opt, "fsid="); found {
			if id != "" || value == "" {
				return ""
			}
			id = value
		}
	}
	return id
}

// Large clusters use one client per exports line. An empty target set must
// never become a bare path (which exports(5) interprets as world access).
func (cfg ownerExportConfig) render(root, generation string, desired map[netip.Addr]bool) []byte {
	var buf strings.Builder
	for _, c := range cfg.comments {
		buf.WriteString(c + "\n")
	}
	if len(desired) == 0 {
		fmt.Fprintf(&buf, "%s%s %s %s\n", ownerExportHeader, root, generation, cfg.options)
	}
	for _, ip := range slices.SortedFunc(maps.Keys(desired), netip.Addr.Compare) {
		fmt.Fprintf(&buf, "%s %s(%s)\n", root, ip, cfg.options)
	}
	return []byte(buf.String())
}

func syncOwnerExportClients(id, generation string, addresses []string) error {
	if err := ownerstorage.VerifyMount(domain.OwnerVolume{SpaceID: id, Generation: generation, Source: true}); err != nil {
		return err
	}
	configPath := filepath.Join("/etc/exports.d", "xirang-native-"+id+".exports")
	for _, p := range []string{filepath.Dir(configPath), configPath} {
		info, err := os.Lstat(p)
		if err != nil {
			// A local-only volume may never have had a published native export.
			if p == configPath && errors.Is(err, os.ErrNotExist) && len(addresses) == 0 {
				err = verifyOwnerExport(ownerstorage.MountPath(id))
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err == nil {
					return errors.New("owner export exists without a managed configuration")
				}
			}
			return err
		}
		validType := info.IsDir()
		if p == configPath {
			validType = info.Mode().IsRegular()
		}
		if !validType || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return errors.New("untrusted managed owner export configuration")
		}
	}
	// Covers direct invocations as well as the serialized host command lane.
	dir, err := os.Open(filepath.Dir(configPath))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock owner export configuration: %w", err)
	}
	return reconcileOwnerExport(configPath, ownerExportTable, ownerstorage.MountPath(id), generation, addresses, runMountCommand)
}

func reconcileOwnerExport(configPath, table, root, generation string, addresses []string, run func(string, ...string) error) error {
	return reconcileScopedExport(configPath, table, root, generation, true, addresses, run)
}

func reconcileScopedExport(configPath, table, root, generation string, requireMount bool, addresses []string, run func(string, ...string) error) error {
	desired := make(map[netip.Addr]bool, len(addresses))
	var retain []netip.Addr
	for _, value := range addresses {
		address, keepOnly := strings.CutPrefix(value, "keep=")
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.Zone() != "" || ip.Is4In6() || ip.String() != address {
			return errors.New("owner export requires canonical unicast client addresses")
		}
		if keepOnly {
			retain = append(retain, ip)
		} else {
			desired[ip] = true
		}
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	config, err := parseScopedExportConfig(string(raw), root, generation, requireMount)
	if err != nil {
		return err
	}
	readActive := func() (map[netip.Addr]string, error) {
		f, err := os.Open(table)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return effectiveOwnerClients(f, root)
	}
	active, err := readActive()
	if err != nil {
		return err
	}
	// While a targeting node has no fresh proof it may retain an existing
	// grant, but this weaker evidence cannot activate a new address.
	for _, ip := range retain {
		if config.clients[ip] && active[ip] != "" {
			desired[ip] = true
		}
	}
	for _, policy := range active {
		if err := checkEffectiveOwnerPolicy(policy, config.options); err != nil {
			return err
		}
	}
	if !maps.Equal(config.clients, desired) {
		if err := writeMountConfiguration(configPath, config.render(root, generation, desired)); err != nil {
			return err
		}
	}
	var add, remove []string
	for ip := range desired {
		if _, ok := active[ip]; !ok {
			add = append(add, nfsSource(ip.String(), root))
		}
	}
	for ip := range active {
		if !desired[ip] {
			remove = append(remove, nfsSource(ip.String(), root))
		}
	}
	if len(add)+len(remove) == 0 {
		return nil
	}
	// Install fresh endpoints before withdrawing old ones. Always attempt
	// revocation, including when granting a different client fails.
	apply := func(hosts []string, revoke bool) error {
		slices.Sort(hosts)
		for batch := range slices.Chunk(hosts, 128) {
			args := batch
			if revoke {
				args = append([]string{"-u"}, batch...)
			}
			if err := run("exportfs", args...); err != nil {
				return err
			}
		}
		return nil
	}
	addErr := apply(add, false)
	if err := errors.Join(addErr, apply(remove, true)); err != nil {
		return err
	}
	active, err = readActive()
	if err != nil {
		return err
	}
	if len(active) != len(desired) {
		return errors.New("effective owner export client count differs")
	}
	for ip := range desired {
		if err := checkEffectiveOwnerPolicy(active[ip], config.options); err != nil {
			return fmt.Errorf("owner export client %s: %w", ip, err)
		}
	}
	return nil
}

func checkEffectiveOwnerPolicy(active, managed string) error {
	if ownerExportFSID(active) != ownerExportFSID(managed) {
		return errors.New("active owner export fsid differs from managed configuration")
	}
	opts := strings.Split(active, ",")
	for required := range strings.SplitSeq(managed, ",") {
		if !slices.Contains(opts, required) {
			return fmt.Errorf("effective owner export lacks managed option %s", required)
		}
	}
	if slices.Contains(opts, "async") {
		return errors.New("effective owner export is asynchronous")
	}
	return nil
}
