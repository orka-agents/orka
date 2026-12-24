package wire

import (
	"runtime/debug"
	"slices"
	"strings"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

const ProtocolRevision = 16

const (
	HeaderContract      = "orka-storage-contract"
	HeaderRevision      = "orka-storage-revision"
	HeaderDataset       = "orka-storage-dataset-bin"
	HeaderEnvelope      = "orka-storage-envelope-bin"
	HeaderTaskDataFence = "orka-storage-task-data-fence-bin"
	HeaderBlobSize      = "orka-storage-blob-size"
	HeaderBlobSHA256    = "orka-storage-blob-sha256"
	HeaderListCount     = "orka-storage-list-count"
)

const unknownName = "unknown"

const MaxMessageBytes = 16 << 20

const MaxChunkBytes = 1 << 20

const DefaultMaxBlobBytes = 64 << 20

type streamShape int

const (
	streamNone streamShape = iota
	streamUpload
	streamDownload
	streamList
)

type method struct {
	name     string
	fullName string
	kind     storagev1.MethodKind
	class    storagev1.CallClass
	since    int
	stream   streamShape
	contract string
	family   string
}

func (m *method) mayChange() bool {
	return m.kind != storagev1.MethodRead
}

var datasetServicePrefix = "/" + storagepb.Dataset_ServiceDesc.ServiceName + "/"

func (m *method) mayOmitDataset() bool {
	return strings.HasPrefix(m.fullName, datasetServicePrefix)
}

func methodByFullName(fullName string) *method {
	if m := methodsByFullName[fullName]; m != nil {
		return m
	}
	return teammateMethodsByFullName[fullName]
}

type ServerInfo struct {
	ProtocolRevision int64
	LibraryVersion   string
	AdapterName      string
	AdapterVersion   string
	Families         []string
}

const (
	maxServerInfoText     = 128
	maxServerInfoFamilies = 256
)

func serverInfoToWire(info ServerInfo) *storagepb.ServerInfo {
	return &storagepb.ServerInfo{
		ProtocolRevision: info.ProtocolRevision,
		LibraryVersion:   sanitizeText(info.LibraryVersion, maxServerInfoText),
		AdapterName:      sanitizeText(info.AdapterName, maxServerInfoText),
		AdapterVersion:   sanitizeText(info.AdapterVersion, maxServerInfoText),
		Families:         sanitizeFamilies(info.Families),
	}
}

func serverInfoFromWire(info *storagepb.ServerInfo) ServerInfo {
	return ServerInfo{
		ProtocolRevision: info.GetProtocolRevision(),
		LibraryVersion:   sanitizeText(info.GetLibraryVersion(), maxServerInfoText),
		AdapterName:      sanitizeText(info.GetAdapterName(), maxServerInfoText),
		AdapterVersion:   sanitizeText(info.GetAdapterVersion(), maxServerInfoText),
		Families:         sanitizeFamilies(info.GetFamilies()),
	}
}

func sanitizeFamilies(families []string) []string {
	var clean []string
	for _, family := range families[:min(len(families), maxServerInfoFamilies)] {
		if family = sanitizeText(family, maxServerInfoText); family != "" {
			clean = append(clean, family)
		}
	}
	slices.Sort(clean)
	return slices.Compact(clean)
}

const (
	modulePath   = "github.com/orka-agents/orka/pkg/storage"
	develVersion = "(devel)"
)

func libraryVersion() string {
	build, ok := debug.ReadBuildInfo()
	if !ok {
		return unknownName
	}
	return libraryVersionIn(build)
}

func libraryVersionIn(build *debug.BuildInfo) string {
	if build.Main.Path == modulePath {
		return build.Main.Version
	}
	for _, dependency := range build.Deps {
		if dependency.Path != modulePath {
			continue
		}
		if dependency.Replace == nil {
			return dependency.Version
		}
		if dependency.Replace.Version == "" {
			return develVersion
		}
		return dependency.Replace.Version
	}
	return unknownName
}
