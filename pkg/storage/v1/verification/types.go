package verification

import "time"

const (
	ValidateReport       Action          = "validate-report"
	VerifyPatch          Action          = "verify-patch"
	Reproduced           Conclusion      = "Reproduced"
	NotReproduced        Conclusion      = "Not reproduced under these conditions"
	UnableToValidate     Conclusion      = "Unable to validate"
	Verified             Conclusion      = "Verified for these checks"
	NotFixed             Conclusion      = "Not fixed"
	PartiallyFixed       Conclusion      = "Partially fixed"
	Regression           Conclusion      = "Introduces a regression"
	UnableToVerify       Conclusion      = "Unable to verify"
	SubmissionPreparing  SubmissionState = "preparing"
	SubmissionRunning    SubmissionState = "running"
	SubmissionTerminal   SubmissionState = "terminal"
	SubmissionCancelling SubmissionState = "cancelling"
	DispatchPlanned      DispatchState   = "planned"
	DispatchCreated      DispatchState   = "created"
	DispatchObserved     DispatchState   = "observed"
	DispatchRecorded     DispatchState   = "recorded"
	DispatchFailed       DispatchState   = "failed"
	RunRunning           RunState        = "running"
	RunFinalized         RunState        = "finalized"
	RunCancelled         RunState        = "cancelled"
	RunInterrupted       RunState        = "interrupted"
	RunInvalid           RunState        = "invalid"
)

type Action string

type ApplicationArchiveMetadata struct {
	ArchiveDigest string `json:"archiveDigest"`
	ArchiveBytes  int64  `json:"archiveBytes"`
	ContentBytes  int64  `json:"contentBytes"`
	Entries       int    `json:"entries"`
}

type ApplicationSourceMetadata struct {
	Version  int                         `json:"version"`
	Original ApplicationArchiveMetadata  `json:"original"`
	Patched  *ApplicationArchiveMetadata `json:"patched,omitempty"`
}

type Assessment struct {
	Conclusion Conclusion    `json:"conclusion"`
	Reason     string        `json:"reason"`
	Checks     []CheckResult `json:"checks"`
}

type Binding struct {
	RunID          string `json:"runID"`
	AttemptID      string `json:"attemptID"`
	OriginalTaskID string `json:"originalTaskID"`
	PatchedTaskID  string `json:"patchedTaskID"`
	ManifestDigest string `json:"manifestDigest"`
}

type BlobReference struct {
	Digest string `json:"digest"`
	Bytes  int    `json:"bytes"`
}

type CapturedOutput struct {
	Digest    string `json:"digest"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
}

type Check struct {
	ID             string      `json:"id"`
	Kind           string      `json:"kind"`
	Command        []string    `json:"command"`
	HTTP           *HTTPCheck  `json:"http,omitempty"`
	Stdin          string      `json:"stdin,omitempty"`
	Healthy        Expectation `json:"healthy"`
	Failure        Expectation `json:"failure"`
	TimeoutSeconds int         `json:"timeoutSeconds"`
	Lifecycle      []string    `json:"lifecycle,omitempty"`
}

type CheckResult struct {
	CheckID         string `json:"checkID"`
	Outcome         string `json:"outcome"`
	Reason          string `json:"reason,omitempty"`
	OriginalOutcome string `json:"originalOutcome,omitempty"`
	PatchedOutcome  string `json:"patchedOutcome,omitempty"`
}

type Conclusion string

type DeclaredChange struct {
	Kind        string   `json:"kind"`
	Paths       []string `json:"paths,omitempty"`
	Description string   `json:"description"`
}

type DispatchState string

type EarlierValidationReference struct {
	RunID          string `json:"runID"`
	ReportDigest   string `json:"reportDigest"`
	ManifestDigest string `json:"manifestDigest"`
	SealDigest     string `json:"sealDigest"`
}

type Environment struct {
	Image               string                   `json:"image"`
	ImageID             string                   `json:"imageID"`
	Platform            string                   `json:"platform"`
	Profile             string                   `json:"profile"`
	BuildCommand        []string                 `json:"buildCommand,omitempty"`
	BuildTimeoutSeconds int                      `json:"buildTimeoutSeconds,omitempty"`
	Variables           map[string]string        `json:"variables,omitempty"`
	Dependencies        map[string]string        `json:"dependencies,omitempty"`
	Services            []Service                `json:"services,omitempty"`
	Requirements        []EnvironmentRequirement `json:"requirements,omitempty"`
}

type EnvironmentRequirement struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type EvidenceRecord struct {
	Observation Observation `json:"observation"`
	Digest      string      `json:"digest"`
	Rejection   string      `json:"rejection,omitempty"`
}

type ExecutionEvidence struct {
	Observation Observation       `json:"observation"`
	Blobs       map[string][]byte `json:"blobs"`
}

type Expectation struct {
	ExitCode int               `json:"exitCode"`
	Stdout   string            `json:"stdout"`
	Services map[string]string `json:"services,omitempty"`
}

type FrozenFile struct {
	Path       string `json:"path"`
	Content    []byte `json:"content"`
	Digest     string `json:"digest"`
	Executable bool   `json:"executable,omitempty"`
}

type HTTPCheck struct {
	Version       int      `json:"version"`
	ServerCommand []string `json:"serverCommand"`
	Path          string   `json:"path"`
}

type Incident struct {
	Kind   string `json:"kind"`
	Slot   string `json:"slot"`
	Digest string `json:"digest"`
	Reason string `json:"reason"`
}

type KubernetesDispatch struct {
	RunID       string        `json:"runID"`
	Side        string        `json:"side"`
	CheckID     string        `json:"checkID"`
	JobName     string        `json:"jobName"`
	SpecDigest  string        `json:"specDigest"`
	JobUID      string        `json:"jobUID,omitempty"`
	PodUID      string        `json:"podUID,omitempty"`
	ContainerID string        `json:"containerID,omitempty"`
	State       DispatchState `json:"state"`
	Failure     string        `json:"failure,omitempty"`
}

type KubernetesSubmission struct {
	Namespace        string            `json:"namespace"`
	RequestID        string            `json:"requestID"`
	SubmittedBy      string            `json:"submittedBy"`
	AttemptID        string            `json:"attemptID"`
	OriginalTaskName string            `json:"originalTaskName"`
	PatchedTaskName  string            `json:"patchedTaskName,omitempty"`
	OriginalTaskUID  string            `json:"originalTaskUID,omitempty"`
	PatchedTaskUID   string            `json:"patchedTaskUID,omitempty"`
	Manifest         Manifest          `json:"manifest"`
	Provenance       map[string][]byte `json:"-"`
	Binding          *Binding          `json:"binding,omitempty"`
	RunID            string            `json:"runID,omitempty"`
	State            SubmissionState   `json:"state"`
	Failure          string            `json:"failure,omitempty"`
	CreatedAt        time.Time         `json:"createdAt"`
	UpdatedAt        time.Time         `json:"updatedAt"`
	Assessment       *Assessment       `json:"assessment,omitempty"`
	RequiredChecks   int               `json:"requiredChecks"`
	RecordedChecks   int               `json:"recordedChecks"`
}

type Manifest struct {
	Version                   int                         `json:"version"`
	Action                    Action                      `json:"action,omitempty"`
	ReportDigest              string                      `json:"reportDigest,omitempty"`
	EarlierValidation         *EarlierValidationReference `json:"earlierValidation,omitempty"`
	DeclaredChanges           []DeclaredChange            `json:"declaredChanges,omitempty"`
	Problem                   string                      `json:"problem"`
	Scope                     []string                    `json:"scope"`
	Gaps                      []string                    `json:"gaps"`
	Sources                   Sources                     `json:"sources"`
	Environment               Environment                 `json:"environment"`
	Files                     []FrozenFile                `json:"files"`
	Checks                    []Check                     `json:"checks"`
	ApplicationSourceMetadata *ApplicationSourceMetadata  `json:"applicationSourceMetadata,omitempty"`
}

type Observation struct {
	RunID           string                    `json:"runID"`
	AttemptID       string                    `json:"attemptID"`
	TaskID          string                    `json:"taskID"`
	ManifestDigest  string                    `json:"manifestDigest"`
	Side            string                    `json:"side"`
	CheckID         string                    `json:"checkID"`
	SourceTree      string                    `json:"sourceTree"`
	ImageID         string                    `json:"imageID"`
	ContainerID     string                    `json:"containerID"`
	JobUID          string                    `json:"jobUID,omitempty"`
	PodUID          string                    `json:"podUID,omitempty"`
	Origin          string                    `json:"origin"`
	StartedAt       time.Time                 `json:"startedAt"`
	FinishedAt      time.Time                 `json:"finishedAt"`
	Executed        bool                      `json:"executed"`
	HTTPCompleted   bool                      `json:"httpCompleted,omitempty"`
	ExitCode        *int                      `json:"exitCode,omitempty"`
	StdoutDigest    string                    `json:"stdoutDigest,omitempty"`
	StdoutBytes     int                       `json:"stdoutBytes"`
	StderrDigest    string                    `json:"stderrDigest,omitempty"`
	StderrBytes     int                       `json:"stderrBytes"`
	TimedOut        bool                      `json:"timedOut"`
	Skipped         bool                      `json:"skipped"`
	OutputTruncated bool                      `json:"outputTruncated"`
	SetupError      string                    `json:"setupError,omitempty"`
	ServiceOutputs  map[string]CapturedOutput `json:"serviceOutputs,omitempty"`
}

type Record struct {
	Manifest   Manifest         `json:"manifest"`
	Binding    Binding          `json:"binding"`
	Provenance []BlobReference  `json:"provenance"`
	Evidence   []EvidenceRecord `json:"evidence"`
	State      RunState         `json:"state"`
	Assessment Assessment       `json:"assessment"`
	Seal       *Seal            `json:"seal,omitempty"`
	Incidents  []Incident       `json:"incidents"`
}

type RunState string

type Seal struct {
	Digest     string     `json:"digest"`
	Content    []byte     `json:"content"`
	Assessment Assessment `json:"assessment"`
}

type Service struct {
	ID          string   `json:"id"`
	Command     []string `json:"command"`
	Port        int      `json:"port"`
	ReadyOutput string   `json:"readyOutput"`
}

type SourceIdentity struct {
	Commit        string `json:"commit,omitempty"`
	Tree          string `json:"tree"`
	ArchiveDigest string `json:"archiveDigest"`
}

type Sources struct {
	Repository  string         `json:"repository"`
	Original    SourceIdentity `json:"original"`
	Patched     SourceIdentity `json:"patched"`
	Paths       []string       `json:"paths,omitempty"`
	PatchDigest string         `json:"patchDigest,omitempty"`
	DiffDigest  string         `json:"diffDigest"`
	DeltaDigest string         `json:"deltaDigest,omitempty"`
}

type SubmissionState string
