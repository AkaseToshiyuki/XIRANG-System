package build

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/runtimecompat"
)

type SoftwareRegistration struct {
	Application         string            `json:"application"`
	Version             string            `json:"version"`
	Path                string            `json:"path"`
	Architecture        string            `json:"architecture"`
	RuntimeNodeIDs      []string          `json:"runtimeNodeIds"`
	RuntimeRequirements map[string]string `json:"runtimeRequirements,omitempty"`
	SHA256              string            `json:"sha256,omitempty"`
}

// Software exposes only the public routing contract. A build recipe can contain
// private command arguments, environment values and source locations.
type Software struct {
	ID                  string            `json:"id"`
	Selector            string            `json:"selector"`
	Source              string            `json:"source"`
	RegisteredAt        time.Time         `json:"registeredAt"`
	Application         string            `json:"application"`
	Version             string            `json:"version"`
	Path                string            `json:"path,omitempty"`
	Architecture        string            `json:"architecture"`
	RuntimeNodeIDs      []string          `json:"runtimeNodeIds"`
	RuntimeRequirements map[string]string `json:"runtimeRequirements,omitempty"`
	SHA256              string            `json:"sha256"`
}

type softwareFiles interface {
	DownloadFile(context.Context, string, string, domain.Principal, io.Writer) error
	CreateSoftwareSnapshot(context.Context, string, domain.Principal, io.Reader) error
}

func softwareSelector(b domain.Build) string {
	selector := b.Artifact.Application + "@" + b.ID
	if len(selector) > 128 || strings.ContainsAny(selector, "\n\r#") {
		return "@" + b.ID
	}
	return selector
}

func softwareInfo(b domain.Build) Software {
	a := b.Artifact
	item := Software{ID: b.ID, Selector: softwareSelector(b), Source: "build", RegisteredAt: b.CreatedAt,
		Application: a.Application, Version: a.Variant, Architecture: a.Architecture,
		RuntimeNodeIDs: a.RuntimeNodeIDs, RuntimeRequirements: a.RuntimeRequirements, SHA256: a.SHA256}
	if b.FinishedAt != nil {
		item.RegisteredAt = *b.FinishedAt
	}
	if b.RegisteredSoftware {
		item.Source, item.Path = "registration", b.Recipe.SourcePath
	}
	return item
}

func (s *Service) ListSoftware(ctx context.Context, application string) ([]Software, error) {
	if len(application) > 128 || strings.ContainsRune(application, 0) {
		return nil, ErrInvalidRequest
	}
	builds, err := s.repository.PublishedBuilds(ctx, application)
	if err != nil {
		return nil, err
	}
	sortPublished(builds)
	items := make([]Software, 0, len(builds))
	for _, b := range builds {
		if b.Published() {
			items = append(items, softwareInfo(b))
		}
	}
	return items, nil
}

func (s *Service) compatibleNodes(ctx context.Context, ids []string, architecture string, requirements map[string]string) error {
	for _, id := range ids {
		node, err := s.repository.GetNode(ctx, id)
		if err != nil || node.ID != id || !node.Schedulable() || !slices.Contains(node.Capabilities, "cgroup-v2-executor-v1") || node.Architecture != architecture {
			return fmt.Errorf("%w: node %q needs a ready %s compute executor", ErrInvalidRequest, id, architecture)
		}
		if ok, reason := runtimecompat.Compatible(requirements, node.RuntimeFacts); !ok {
			return fmt.Errorf("%w: node %q: %s", ErrInvalidRequest, id, reason)
		}
	}
	return nil
}

// Once submitted, the task keeps its digest, signature, immutable URI and
// eligible nodes. Current runtime facts are rechecked by scheduler and Agent.
func (s *Service) mountedTargets(ctx context.Context, b domain.Build) ([]string, error) {
	space, err := s.repository.GetSharedSpace(ctx, domain.BuildSpaceID)
	if err != nil {
		return nil, err
	}
	if space.ID != domain.BuildSpaceID || space.Purpose != domain.SharedSpacePurposeBuild ||
		(space.Status != "active" && space.Status != "degraded") ||
		softwareURI(filepath.Join(space.MountPath, b.Recipe.PublishPath)) != b.Artifact.URI {
		return nil, fmt.Errorf("%w: the registered Build mount changed", ErrConflict)
	}
	nodes := make(map[string]bool, len(space.Results))
	for _, r := range space.Results {
		if r.Status == "mounted" || r.Status == "available" && r.NodeID == space.SourceNodeID && space.MountPath == space.SourcePath {
			nodes[r.NodeID] = true
		}
	}
	var ids []string
	for _, id := range b.Artifact.RuntimeNodeIDs {
		if nodes[id] {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func softwareURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func validSoftwareSignature(a domain.BuildArtifact, signature []byte) bool {
	key, err := base64.StdEncoding.DecodeString(a.PublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return false
	}
	digest, err := hex.DecodeString(a.SHA256)
	return err == nil && len(digest) == sha256.Size && ed25519.Verify(key, digest, signature)
}

var softwareName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)

func (s *Service) RegisterSoftware(ctx context.Context, input SoftwareRegistration, actor domain.Principal) (Software, error) {
	if actor.Role != "admin" {
		return Software{}, ErrForbidden
	}
	files, ok := s.sharedFiles.(softwareFiles)
	if !ok {
		return Software{}, ErrUnavailable
	}
	if !softwareName.MatchString(input.Application) || !softwareName.MatchString(input.Version) ||
		!validSharedBuildPath(input.Path) || !safeRelative(input.Path) || strings.ContainsAny(input.Path, "\r\n") ||
		strings.HasPrefix(input.Path, domain.SoftwareSnapshotDirectory+"/") || len(filepath.Base(input.Path)) > 255 {
		return Software{}, fmt.Errorf("%w: expected a software name, version and a clean relative Build path", ErrInvalidRequest)
	}
	if input.SHA256 != "" {
		if d, err := hex.DecodeString(input.SHA256); err != nil || len(d) != sha256.Size {
			return Software{}, fmt.Errorf("%w: invalid SHA-256", ErrInvalidRequest)
		}
	}
	nodes, err := normalizeRuntimeNodeIDs(input.RuntimeNodeIDs)
	if err != nil {
		return Software{}, err
	}
	requirements := map[string]string{"os": "linux", "arch": input.Architecture}
	maps.Copy(requirements, input.RuntimeRequirements)
	if requirements["os"] != "linux" || requirements["arch"] != input.Architecture || runtimecompat.ValidateRequirements(requirements) != nil {
		return Software{}, fmt.Errorf("%w: invalid or conflicting runtime requirements", ErrInvalidRequest)
	}
	if err := s.compatibleNodes(ctx, nodes, input.Architecture, requirements); err != nil {
		return Software{}, err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Software{}, err
	}
	id := "build_" + hex.EncodeToString(nonce[:])
	relative := filepath.Join(domain.SoftwareSnapshotDirectory, id)
	path, err := s.sharedFiles.PlanBuildPublication(ctx, domain.BuildSpaceID, relative, actor, nodes)
	if err != nil {
		return Software{}, err
	}
	spool, err := s.newSourceSpool()
	if err != nil {
		return Software{}, err
	}
	defer spool.close()
	hash := sha256.New()
	if err := files.DownloadFile(ctx, domain.BuildSpaceID, input.Path, actor, io.MultiWriter(spool, hash)); err != nil {
		return Software{}, err
	}
	digest := hash.Sum(nil)
	sum := hex.EncodeToString(digest)
	if input.SHA256 != "" && !strings.EqualFold(input.SHA256, sum) {
		return Software{}, fmt.Errorf("%w: Build file SHA-256 mismatch", ErrInvalidRequest)
	}
	abi, err := executableABI(spool.file, input.Architecture)
	if err != nil {
		return Software{}, err
	}
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	existing, err := s.repository.PublishedBuilds(ctx, input.Application)
	if err != nil {
		return Software{}, err
	}
	for _, b := range existing {
		if b.Artifact.Variant == input.Version && b.Artifact.Architecture == input.Architecture {
			return Software{}, fmt.Errorf("%w: version and architecture already published", ErrConflict)
		}
	}
	if err := files.CreateSoftwareSnapshot(ctx, relative, actor, io.NewSectionReader(spool.file, 0, spool.size)); err != nil {
		return Software{}, err
	}
	// Check the actual storage worker output before approving the route.
	hash.Reset()
	if err := files.DownloadFile(ctx, domain.BuildSpaceID, relative, actor, hash); err != nil {
		return Software{}, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return Software{}, fmt.Errorf("%w: stored snapshot digest differs", ErrConflict)
	}
	// Storage and permissions can change during a large transfer.
	current, err := s.sharedFiles.PlanBuildPublication(ctx, domain.BuildSpaceID, relative, actor, nodes)
	if err != nil {
		return Software{}, err
	}
	if current != path {
		return Software{}, fmt.Errorf("%w: shared Build mount changed during registration", ErrConflict)
	}
	if err := s.compatibleNodes(ctx, nodes, input.Architecture, requirements); err != nil {
		return Software{}, err
	}
	signature, key := s.signArtifactDigest(digest)
	now := s.now().UTC()
	b := domain.Build{ID: id, RegisteredSoftware: true, OwnerID: principalID(actor), OwnerName: principalName(actor), Status: domain.BuildStatusSucceeded,
		CreatedAt: now, StartedAt: now, FinishedAt: &now, WorkerID: "shared-build",
		Recipe: domain.BuildRecipe{Name: input.Application, Application: input.Application, Variant: input.Version, Architecture: input.Architecture,
			SourceSpaceID: domain.BuildSpaceID, SourcePath: input.Path, SourceSHA256: sum,
			OutputSpaceID: domain.BuildSpaceID, PublishPath: relative, OutputPath: filepath.Base(input.Path), RuntimeEntrypoint: filepath.Base(input.Path),
			RuntimeNodeIDs: nodes, RuntimeRequirements: requirements},
		Artifact: domain.BuildArtifact{Application: input.Application, Variant: input.Version, Architecture: input.Architecture, ABI: abi,
			URI: softwareURI(path), SHA256: sum, Signature: signature, PublicKey: key, Entrypoint: filepath.Base(input.Path),
			RuntimeNodeIDs: nodes, RuntimeRequirements: requirements, RoutingApproved: true, RoutingUpdatedAt: &now},
	}
	audit := &domain.AuditEvent{ID: "software_registered_" + id, ActorType: actor.AuthMethod, ActorID: actor.Subject,
		Action: "software.registered", TargetKind: "native_build", TargetID: id, Outcome: "succeeded", OccurredAt: now,
		Details: map[string]string{"application": input.Application, "version": input.Version, "architecture": input.Architecture, "sha256": sum, "nodeIds": strings.Join(nodes, ",")}}
	if err := s.repository.PutBuildWithAudit(ctx, b, audit); err != nil {
		return Software{}, err
	}
	return softwareInfo(b), nil
}

// Inspect the supplied file without executing it or loading its libraries.
func executableABI(input io.ReaderAt, architecture string) (string, error) {
	f, err := elf.NewFile(input)
	if err != nil || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) || f.Entry == 0 {
		return "", fmt.Errorf("%w: expected a 64-bit Linux ELF executable", ErrInvalidRequest)
	}
	defer f.Close()
	abi := fmt.Sprintf("elf/%s/%s", f.Class, f.Machine)
	if abiMatchesArchitecture(abi+";", architecture) {
		for _, p := range f.Progs {
			if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && f.Entry >= p.Vaddr && f.Entry-p.Vaddr < p.Filesz {
				return abi, nil
			}
		}
	}
	return "", fmt.Errorf("%w: ELF architecture or entrypoint does not match %q", ErrInvalidRequest, architecture)
}
