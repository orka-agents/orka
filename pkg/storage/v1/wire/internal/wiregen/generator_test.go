package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

const (
	testContractDir = "../../.."
	testWireDir     = "../.."
)

func realModel(t *testing.T) *model {
	t.Helper()
	contract, err := loadContract(testContractDir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := buildModel(contract, storagev1.LookupMethod, wireFiles(), currentRevision(t))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func currentRevision(t *testing.T) int {
	t.Helper()
	revision, err := loadProtocolRevision(filepath.Join(testWireDir, "protocol.go"))
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

func TestGeneratedFilesAreCurrent(t *testing.T) {
	revision := currentRevision(t)
	contract, err := loadContract(testContractDir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := buildModel(contract, storagev1.LookupMethod, wireFiles(), revision)
	if err != nil {
		t.Fatal(err)
	}
	outputs, err := render(m)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range outputs {
		got, err := os.ReadFile(filepath.Join(testWireDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale; run make generate-storage", name)
		}
	}
}

func expectProblem(t *testing.T, contractDir string, files []protoreflect.FileDescriptor, want ...string) {
	t.Helper()
	expectCatalogProblem(t, contractDir, storagev1.LookupMethod, files, want...)
}

func expectCatalogProblem(t *testing.T, contractDir string, catalog lookupMethod, files []protoreflect.FileDescriptor, want ...string) {
	t.Helper()
	contract, err := loadContract(contractDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = buildModel(contract, catalog, files, currentRevision(t))
	if err == nil {
		t.Fatalf("generation succeeded; want a failure naming %q", want)
	}
	for _, text := range want {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("generation error does not name %q:\n%v", text, err)
		}
	}
}

func editedContract(t *testing.T, old, replacement string) string {
	t.Helper()
	dir := t.TempDir()
	names, err := filepath.Glob(filepath.Join(testContractDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	replaced := false
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), old) {
			content, replaced = []byte(strings.Replace(string(content), old, replacement, 1)), true
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(name)), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !replaced {
		t.Fatalf("no contract source contains %q", old)
	}
	return dir
}

func editedWire(t *testing.T, edit func(map[string]*descriptorpb.FileDescriptorProto)) []protoreflect.FileDescriptor {
	t.Helper()
	protos := map[string]*descriptorpb.FileDescriptorProto{}
	set := &descriptorpb.FileDescriptorSet{}
	seen := map[string]bool{}
	var add func(file protoreflect.FileDescriptor)
	add = func(file protoreflect.FileDescriptor) {
		if seen[file.Path()] {
			return
		}
		seen[file.Path()] = true
		for index := 0; index < file.Imports().Len(); index++ {
			add(file.Imports().Get(index).FileDescriptor)
		}
		fileProto := protodesc.ToFileDescriptorProto(file)
		protos[file.Path()] = fileProto
		set.File = append(set.File, fileProto)
	}
	for _, file := range wireFiles() {
		add(file)
	}
	edit(protos)
	registry, err := protodesc.NewFiles(set)
	if err != nil {
		t.Fatal(err)
	}
	var files []protoreflect.FileDescriptor
	registry.RangeFilesByPackage(wirePackage, func(file protoreflect.FileDescriptor) bool {
		files = append(files, file)
		return true
	})
	return files
}

func message(t *testing.T, protos map[string]*descriptorpb.FileDescriptorProto, file, name string) *descriptorpb.DescriptorProto {
	t.Helper()
	for _, candidate := range protos["orka/storage/v1/"+file].GetMessageType() {
		if candidate.GetName() == name {
			return candidate
		}
	}
	t.Fatalf("no message %s in %s", name, file)
	return nil
}

func TestGenerationFailsWhenAHiddenGoFieldHasNoWireField(t *testing.T) {
	contract := editedContract(t, "\tGoalComplete bool\n", "\tReviewerNote string `json:\"-\"`\n\tGoalComplete bool\n")
	expectProblem(t, contract, wireFiles(), `PlanState.ReviewerNote (json "-") has no field in wire message PlanState`)
}

func TestGenerationFailsWhenAWireFieldHasNoGoField(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		plan := message(t, protos, "results.proto", "PlanState")
		plan.Field = append(plan.Field, &descriptorpb.FieldDescriptorProto{
			Name: new("archived"), Number: new(int32(20)), JsonName: new("archived"),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(),
		})
	})
	expectProblem(t, testContractDir, files, "wire field orka.storage.v1.PlanState.archived has no field in Go record PlanState")
}

func TestGenerationFailsWhenAMethodHasNoRPC(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		results := protos["orka/storage/v1/results.proto"].GetService()[0]
		var kept []*descriptorpb.MethodDescriptorProto
		for _, method := range results.GetMethod() {
			if method.GetName() != "DeletePlan" {
				kept = append(kept, method)
			}
		}
		results.Method = kept
	})
	expectProblem(t, testContractDir, files, "method DeletePlan has no RPC in service Results")
}

func TestGenerationFailsWhenAnRPCHasNoMethod(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		results := protos["orka/storage/v1/results.proto"].GetService()[0]
		extra := proto.Clone(results.GetMethod()[0]).(*descriptorpb.MethodDescriptorProto)
		extra.Name = new("ArchivePlan")
		results.Method = append(results.Method, extra)
	})
	expectProblem(t, testContractDir, files, "RPC orka.storage.v1.Results.ArchivePlan has no method")
}

func TestGenerationFailsWhenAParameterIsRenamed(t *testing.T) {
	contract := editedContract(t, "DeletePlan(ctx context.Context, namespace, taskName string) error",
		"DeletePlan(ctx context.Context, namespace, task string) error")
	expectProblem(t, contract, wireFiles(),
		"parameter task of DeletePlan has no field in DeletePlanRequest",
		"request field orka.storage.v1.DeletePlanRequest.task_name has no parameter in method DeletePlan")
}

func TestGenerationFailsOnATypeOutsideTheMappingTable(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, field := range message(t, protos, "results.proto", "PlanState").GetField() {
			if field.GetName() == "iteration" {
				field.Type = descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()
			}
		}
	})
	expectProblem(t, testContractDir, files, "the Go type int and wire field orka.storage.v1.PlanState.iteration (string) are not a pair")
}

func TestGenerationFailsOnInconsistentRevisions(t *testing.T) {
	revision := currentRevision(t)
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, method := range protos["orka/storage/v1/results.proto"].GetService()[0].GetMethod() {
			if method.GetName() == "GetPlan" {
				proto.SetExtension(method.GetOptions(), storagepb.E_RpcSince, int32(revision+1))
			}
		}
		for _, field := range message(t, protos, "results.proto", "SavePlanRequest").GetField() {
			if field.GetName() == "plan" {
				if field.Options == nil {
					field.Options = &descriptorpb.FieldOptions{}
				}
				proto.SetExtension(field.Options, storagepb.E_Since, int32(1))
			}
		}
		for _, method := range protos["orka/storage/v1/messages.proto"].GetService()[0].GetMethod() {
			if method.GetName() == "SendMessage" {
				proto.SetExtension(method.GetOptions(), storagepb.E_Kind, storagepb.MethodKind_METHOD_KIND_UNSPECIFIED)
			}
		}
	})
	expectProblem(t, testContractDir, files,
		fmt.Sprintf("orka.storage.v1.Results.GetPlan has rpc_since %d outside 1 to %d", revision+1, revision),
		"request field orka.storage.v1.SavePlanRequest.plan has since 1",
		"orka.storage.v1.Messages.SendMessage declares no kind")
}

func TestNewerRequestFields(t *testing.T) {
	newer := func(messages ...string) []protoreflect.FileDescriptor {
		return editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
			for _, name := range messages {
				for _, field := range message(t, protos, "results.proto", name).GetField() {
					if field.GetName() == "task_name" {
						if field.Options == nil {
							field.Options = &descriptorpb.FieldOptions{}
						}
						proto.SetExtension(field.Options, storagepb.E_Since, int32(2))
					}
				}
			}
		})
	}
	contract, err := loadContract(testContractDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = buildModel(contract, storagev1.LookupMethod, newer("SavePlanRequest"), currentRevision(t))
	if err == nil || !strings.Contains(err.Error(), "request field orka.storage.v1.SavePlanRequest.task_name of write SavePlan cannot declare since") {
		t.Fatalf("a write with a newer request field generated: %v", err)
	}

	m, err := buildModel(contract, storagev1.LookupMethod, newer("GetPlanRequest"), currentRevision(t))
	if err != nil {
		t.Fatal(err)
	}
	outputs, err := render(m)
	if err != nil {
		t.Fatal(err)
	}
	service := string(outputs["zz_generated.service.go"])
	for _, want := range []string{
		`client.checkNewerParameter(&methodGetPlan, "taskName", 2, taskName)`,
		"if client.serverRevision >= 2 {",
	} {
		if !strings.Contains(service, want) {
			t.Errorf("the generated GetPlan does not contain %q", want)
		}
	}
}

func TestGenerationFailsWhenTwoFieldsClaimOneWireField(t *testing.T) {
	contract := editedContract(t, "\tGoalComplete bool\n", "\tSUMMARY string\n\tGoalComplete bool\n")
	expectProblem(t, contract, wireFiles(),
		"field PlanState.SUMMARY maps to wire field orka.storage.v1.PlanState.summary, which another field already carries")
}

func TestGenerationFailsWhenAKindDiffersFromTheMethodCatalog(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, method := range protos["orka/storage/v1/results.proto"].GetService()[0].GetMethod() {
			if method.GetName() == "GetPlan" {
				proto.SetExtension(method.GetOptions(), storagepb.E_Kind, storagepb.MethodKind_METHOD_KIND_WRITE)
			}
		}
	})
	expectProblem(t, testContractDir, files, "orka.storage.v1.Results.GetPlan declares kind write but the method catalog gives read")
}

func TestGenerationFailsWhenTheCatalogDisagrees(t *testing.T) {
	catalog := func(name string) (storagev1.MethodInfo, bool) {
		switch name {
		case "GetPlan":
			return storagev1.MethodInfo{}, false
		case "SavePlan":
			info, _ := storagev1.LookupMethod(name)
			info.Contract = storagev1.ArtifactsContract
			return info, true
		}
		return storagev1.LookupMethod(name)
	}
	expectCatalogProblem(t, testContractDir, catalog, wireFiles(),
		"method GetPlan is not in the contract's method catalog",
		`the method catalog gives SavePlan contract part "artifacts.v1", but service Results serves "state.v1"`)
}

func TestGenerationFailsOnAMisplacedWriteBack(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, field := range message(t, protos, "results.proto", "GetPlanResponse").GetField() {
			if field.Options == nil {
				field.Options = &descriptorpb.FieldOptions{}
			}
			proto.SetExtension(field.Options, storagepb.E_WriteBack, true)
		}
		deleted := message(t, protos, "results.proto", "DeletePlanResponse")
		deleted.Field = append(deleted.Field, &descriptorpb.FieldDescriptorProto{
			Name: new("namespace"), Number: new(int32(1)), JsonName: new("namespace"),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			Options: &descriptorpb.FieldOptions{},
		})
		proto.SetExtension(deleted.Field[0].Options, storagepb.E_WriteBack, true)
	})
	expectProblem(t, testContractDir, files,
		"response field orka.storage.v1.GetPlanResponse.plan writes back, but GetPlan is not a write",
		"response field orka.storage.v1.DeletePlanResponse.namespace writes back parameter namespace of DeletePlan, which is not a pointer")
}

func TestGenerationFailsWithoutAWriteBack(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, field := range message(t, protos, "messages.proto", "SendMessageResponse").GetField() {
			proto.SetExtension(field.Options, storagepb.E_WriteBack, false)
		}
	})
	expectProblem(t, testContractDir, files, "method SendMessage returns 0 values but SendMessageResponse has 1 fields")
}

func TestGenerationFailsWhenAMessageHasNoGoRecord(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		file := protos["orka/storage/v1/results.proto"]
		file.MessageType = append(file.MessageType, &descriptorpb.DescriptorProto{Name: new("PlanHistory")})
	})
	expectProblem(t, testContractDir, files, "wire message orka.storage.v1.PlanHistory has no Go contract record")
}

func TestSnakeCaseMatchesWireNames(t *testing.T) {
	for goName, want := range map[string]string{
		"DatasetID": "dataset_id", "taskName": "task_name", "ID": "id", "HTTPStatus": "http_status",
		"TaskUID": "task_uid", "MaxArtifactBytes": "max_artifact_bytes", "msg": "msg", "Retry2After": "retry2_after",
	} {
		if got := snakeCase(goName); got != want {
			t.Errorf("snakeCase(%q) = %q, want %q", goName, got, want)
		}
	}
}

func TestGoCamelCaseMatchesProtocGenGo(t *testing.T) {
	checked := 0
	for _, file := range wireFiles() {
		for index := 0; index < file.Messages().Len(); index++ {
			desc := file.Messages().Get(index)
			messageType, err := protoregistry.GlobalTypes.FindMessageByName(desc.FullName())
			if err != nil {
				t.Fatal(err)
			}
			goType := reflect.TypeOf(messageType.Zero().Interface()).Elem()
			if goType.Name() != goCamelCase(string(desc.Name())) {
				t.Errorf("message %s is generated as %s", desc.Name(), goType.Name())
			}
			for fieldIndex := 0; fieldIndex < desc.Fields().Len(); fieldIndex++ {
				name := goCamelCase(string(desc.Fields().Get(fieldIndex).Name()))
				if _, ok := goType.FieldByName(name); !ok {
					t.Errorf("%s has no Go field %s", goType.Name(), name)
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Fatal("no wire fields checked")
	}
}

func TestModelCoversTheMappedFamilies(t *testing.T) {
	m := realModel(t)
	methods := map[string]bool{}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			methods[method.name] = true
		}
	}
	for _, name := range []string{"Describe", "HealthCheck", "SendMessage", "ListUnreadMessages", "ConsumeMessages",
		"DeleteTaskMessages", "DeleteParentMessages", "SavePlan", "GetPlan", "DeletePlan", "SaveResult", "GetResult",
		"DeleteResult", "SavePromptResultReceipt", "GetPromptResultReceipt", "SaveArtifact", "GetArtifact",
		"ListArtifacts", "DeleteArtifacts", "AppendExecutionEvent", "ListExecutionEvents", "ListSessionExecutionEvents",
		"GetLatestExecutionEventSeq", "GetLatestExecutionEventSeqs", "DeleteExecutionEvents", "AppendExecutionEventIfAbsent",
		"AppendExecutionEventWithPlanIfAbsent", "AppendExecutionEventsIfAbsent", "ResolveOperation", "PruneOperationReceipts",
		"AdvanceControllerEpoch", "GetControllerEpochMirror", "BindDataset", "GetDatasetBinding", "DetachDatasetBinding",
		"UpdateBindingKeyFingerprint", "CompleteDatasetBootstrap", "AdvanceWriteWatermark", "GetWriteWatermark",
		"GetSessionTurnCleanupReceipt", "SyncControllerEpochMirror", "RevokeTaskJob", "CheckTaskJobAuthority",
		"DeleteTaskJobRevocations", "GetSessionCleanupIntent", "ListSessionCleanupIntents", "ListSessionCleanupTurns",
		"GetSessionCleanupCompletion", "HasSessionCleanupFenceForUID", "GetSessionCleanupIdentity",
		"BindSessionCleanupIdentity", "HasSessionCleanupIntent", "PrepareSessionCleanup", "CompleteSessionCleanup",
		"ResolveTaskDataFence", "RegisterTaskDataFence", "ReleaseTaskDataFence", "CheckTaskDataFence",
		"CountUnsettledOutboxProjections", "EnqueueOutboxProjectionRecord", "GetOutboxProjection",
		"ClaimOutboxProjectionRecords", "CompleteOutboxProjectionRecord", "CreateSession", "GetSession", "ListSessions",
		"ListSessionsPage", "DeleteSession", "AcquireLock", "ReleaseLock", "IsLocked", "AppendMessages", "LoadTranscript",
		"LoadTranscriptThrough", "SearchTranscript", "UpdateTokenCounts", "GetSessionType", "GetSessionCreatedAt",
		"AcquireChatTurn", "ReleaseChatTurn", "CommitSessionTurn", "AppendMessagesWithLock", "UpdateTokenCountsWithLock",
		"ReleaseLockWithTokenUsage", "ReadSessionSoul", "EnsureSessionSoulWithLock", "ProjectSessionLineage",
		"GetSessionLineage", "CreateSessionTurnRecord", "GetSessionTurn", "ReadSessionTurnFinalizationBasis",
		"CommitSealedSessionTurnFinalization", "ActivateSessionTurnProjection", "RegisterUsageWork", "RegisterUsageTask",
		"RecordUsage", "LinkUsagePullRequest", "RecordUsagePullRequest", "LoadUsage", "ListUsagePullRequestLinks",
		"ListUsageTasksInSessions", "PruneUsage", "ListTaskCounterObservations", "CreateSealedAgentExecutionSnapshot",
		"GetSealedAgentExecutionSnapshot", "ListSealedAgentExecutionSnapshots", "DeleteAgentExecutionSnapshots",
		"ListAgentExecutionSnapshotMetadataBefore", "CountAgentExecutionSnapshotReferences", "DeleteAgentExecutionSnapshot",
		"GetSealedNativeSession", "SaveSealedNativeSession", "StageSealedNativeSessionImport", "ListSealedNativeSessions", "UpsertRepositoryMonitor",
		"GetRepositoryMonitor", "DeleteRepositoryMonitor", "CreateMonitorRun", "UpdateMonitorRun", "GetMonitorRun",
		"ListMonitorRuns", "UpsertMonitorItem", "GetMonitorItem", "ListMonitorItems", "CreateWorkAction",
		"UpdateWorkAction", "GetWorkAction", "ListWorkActions", "CancelWorkActions", "MarkWorkActionRetryPending",
		"CreateActionRecord", "UpdateActionRecord", "GetActionRecord", "ListActionRecords", "CreateReviewRecord",
		"GetReviewRecord", "ListReviewRecords", "CreateReviewPublishRecord", "UpdateReviewPublishRecord",
		"GetReviewPublishRecord", "ListReviewPublishRecords", "CreateCommandEvent", "UpdateCommandEvent",
		"GetCommandEvent", "ListCommandEvents", "CreateImplementationJob", "UpdateImplementationJob",
		"GetImplementationJob", "ListImplementationJobs", "CountImplementationJobs", "CreateGitHubMutationRecord",
		"UpdateGitHubMutationRecord", "GetGitHubMutationRecord", "ListGitHubMutationRecords", "CreateRepairJob",
		"UpdateRepairJob", "GetRepairJob", "ListRepairJobs", "CreateMonitorEvent", "ListMonitorEvents",
		"AdmitGatewayEvent", "GetGatewayEvent", "GetGatewayEventDuplicate", "GetGatewayEventForTask",
		"HasGatewayTaskTombstone", "ListGatewayEvents", "ClaimNextGatewayEvent", "RenewGatewayEventClaim",
		"FreezeGatewayEventTaskRuntimeAllowedTools", "MarkGatewayEventTaskCreated", "RetryGatewayEvent",
		"DeferGatewayEventProjection", "ExpireGatewayEvent", "ExpireGatewayEventWithDelivery",
		"MarkExpiredGatewayEventDeadLettered", "ProjectGatewayTerminal", "GetGatewayQueueStats", "GetGatewayMessageBudget",
		"EnqueueGatewayMessage", "CreateGatewayDelivery", "GetGatewayDelivery", "ListGatewayDeliveries",
		"ClaimNextGatewayDelivery", "MarkGatewayDeliveryDelivered", "ScheduleGatewayDeliveryRetry",
		"MarkGatewayDeliveryTerminal", "RetryGatewayDelivery", "MaintainGatewayRecords", "GetGatewayTaskCleanupReceipt",
		"ListGatewayTaskCleanupReceipts", "DeleteGatewayTaskCleanupReceipt", "ListGatewaySessionCleanupCandidates",
		"GetScanTaskIngestion", "CompleteScanTaskIngestion",
		"CreateScanRun", "UpdateScanRun", "GetScanRun", "ListScanRuns", "ListActiveScanRuns",
		"ListScanRunsPendingCancellation", "RequestScanRunCancellation", "CompleteScanRunCancellation",
		"UpsertReviewSlice", "ListReviewSlices", "GetReviewSlice", "UpdateReviewSliceStatus", "GetLatestThreatModel",
		"SaveThreatModel", "SaveThreatModelIfVersion", "UpsertFinding", "UpsertObservedFinding", "GetFinding",
		"ListFindings", "GetFindingCounts", "UpdateFindingState", "ResolveFindingIfCurrent", "MarkFindingDuplicate",
		"CreatePatchProposal", "UpdatePatchProposal", "BindPatchProposalPublicationEvidence", "ListPatchProposals",
		"CreateDroppedFinding", "ListDroppedFindings", "PreviewScanTaskIngestion", "CommitScanTaskIngestion"} {
		if !methods[name] {
			t.Errorf("method %s has no RPC", name)
		}
	}
	records := map[string]bool{}
	for _, rec := range m.records {
		records[rec.name] = true
	}
	for _, name := range []string{"Message", "ConsumeMessagesRequest", "PlanState", "ProviderInfo", "ProviderLimits",
		"DatasetBootstrap", "DatasetUsage", "DatasetBinding", "BindingConflictError", "WriteEnvelope",
		"ControllerEpochFence", "TaskDataFence", "TaskJobIdentity", "PromptResultReceipt", "ArtifactOwner",
		"ArtifactKey", "ArtifactMetadata", "SaveArtifactRequest", "ExecutionEvent", "SessionExecutionEvent",
		"ExecutionEventUsage", "UsageObservation", "ExecutionEventAppend", "ExecutionEventAppendResult", "OperationOutcome",
		"ControllerEpoch", "ControllerEpochMirrorState", "DetachDatasetRequest", "UpdateBindingKeyRequest", "WriteWatermark",
		"SessionTurnCleanupReceipt", "SessionTurnKey", "PublicationReceipt", "SessionCleanupIntent", "SessionTurn",
		"SessionCleanupCompletion", "CompleteSessionCleanupRequest", "OutboxProjection", "ClaimOutboxProjectionsRequest",
		"CompleteOutboxProjectionRequest", "SessionRecord", "SessionMessage", "SessionMetadata", "SessionPageCursor",
		"SessionOwnerWrite", "SessionSoulState", "SessionLineage", "TranscriptSearchFilter", "TranscriptSearchResult",
		"CreateSessionTurnRecordRequest", "SealedNativeSession", "SessionTurnFinalizationBasis",
		"SealedNativeSessionFinalization", "SealedSessionTurnFinalization", "ActivateSessionTurnProjectionRequest",
		"UsageWorkRequest", "UsageTask", "UsageRequester", "UsageGatewayOwner", "UsageTaskPhase", "UsagePRLink",
		"UsagePullRequest", "UsageFilter", "UsageData",
		"AgentExecutionSnapshotKey", "SealedAgentExecutionSnapshot", "SealedAgentExecutionSnapshotPage",
		"AgentExecutionSnapshotMetadata", "AgentExecutionSnapshotReferenceCounts", "SaveSealedNativeSessionRequest",
		"NativeSessionImportReceipt", "StageSealedNativeSessionImportRequest", "SealedNativeSessionPage",
		"RepositoryMonitorRecord", "MonitorRun", "MonitorRunFilter", "MonitorItem", "MonitorItemFilter", "WorkAction",
		"MarkWorkActionRetryPendingRequest", "WorkActionFilter", "ActionRecord", "ActionRecordFilter", "ReviewRecord",
		"ReviewRecordFilter", "ReviewPublishRecord", "ReviewPublishRecordFilter", "CommandEvent", "CommandEventFilter",
		"ImplementationJob", "ImplementationJobFilter", "GitHubMutationRecord", "GitHubMutationRecordFilter",
		"RepairJob", "RepairJobFilter", "MonitorEvent", "MonitorEventFilter",
		"ScanTaskIdentity", "ScanTaskIngestion", "ScanRun", "ThreatModel", "ChangedLineRange", "ReviewSliceFile",
		"ReviewSliceTest", "ReviewSlice", "ReviewSliceFilter", "Finding", "FindingEvidenceRef", "FindingFilter", "FindingCounts",
		"DroppedFinding", "DroppedFindingFilter", "PatchProposal", "PatchPublicationEvidence", "PatchPullRequestEvidence",
		"PullRequestIntent", "ScanRunKey", "ReviewSliceKey", "ThreatModelKey", "FindingKey",
		"ReviewSliceStatusUpdate", "FindingDuplicate", "ScanIngestionStep", "ScanIngestionReadResult", "ScanIngestionPreview",
		"ScanTaskIngestionCommit"} {
		if !records[name] {
			t.Errorf("record %s is not mapped", name)
		}
	}
}

func methodProto(t *testing.T, protos map[string]*descriptorpb.FileDescriptorProto, file, name string) *descriptorpb.MethodDescriptorProto {
	t.Helper()
	for _, method := range protos["orka/storage/v1/"+file].GetService()[0].GetMethod() {
		if method.GetName() == name {
			return method
		}
	}
	t.Fatalf("no RPC %s in %s", name, file)
	return nil
}

func field(t *testing.T, message *descriptorpb.DescriptorProto, name string) *descriptorpb.FieldDescriptorProto {
	t.Helper()
	for _, candidate := range message.GetField() {
		if candidate.GetName() == name {
			return candidate
		}
	}
	t.Fatalf("no field %s in %s", name, message.GetName())
	return nil
}

func setBlob(field *descriptorpb.FieldDescriptorProto, blob bool) {
	if field.Options == nil {
		field.Options = &descriptorpb.FieldOptions{}
	}
	proto.SetExtension(field.Options, storagepb.E_Blob, blob)
}

func TestGenerationFailsOnInconsistentStreams(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		setBlob(field(t, message(t, protos, "messages.proto", "Message"), "content"), true)
		setBlob(field(t, message(t, protos, "results.proto", "GetResultResponse"), "data"), false)
		proto.SetExtension(methodProto(t, protos, "artifacts.proto", "SaveArtifact").GetOptions(), storagepb.E_Kind,
			storagepb.MethodKind_METHOD_KIND_READ)
		methodProto(t, protos, "results.proto", "GetPromptResultReceipt").ClientStreaming = new(true)
	})
	expectProblem(t, testContractDir, files,
		"blob field orka.storage.v1.Message.content must be a singular bytes field",
		"orka.storage.v1.Results.GetResult has 0 blob fields in its request and 0 in its response",
		"orka.storage.v1.Artifacts.SaveArtifact streams its request, so it must be a write",
		"orka.storage.v1.Results.GetPromptResultReceipt streams in both directions")
}

func setList(field *descriptorpb.FieldDescriptorProto) {
	if field.Options == nil {
		field.Options = &descriptorpb.FieldOptions{}
	}
	proto.SetExtension(field.Options, storagepb.E_List, true)
}

func TestGenerationFailsOnInconsistentLists(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		methodProto(t, protos, "artifacts.proto", "ListArtifacts").ServerStreaming = new(false)
		setList(field(t, message(t, protos, "artifacts.proto", "ListArtifactsRequest"), "owner"))
		setList(field(t, message(t, protos, "artifacts.proto", "GetArtifactResponse"), "content_type"))
	})
	expectProblem(t, testContractDir, files,
		"orka.storage.v1.Artifacts.ListArtifacts marks orka.storage.v1.ListArtifactsResponse.artifacts as a list, "+
			"but only a server-streaming read streams a list",
		"orka.storage.v1.Artifacts.ListArtifacts marks request field orka.storage.v1.ListArtifactsRequest.owner as a list",
		"list field orka.storage.v1.GetArtifactResponse.content_type must be a repeated message field",
		"orka.storage.v1.Artifacts.GetArtifact has 0 blob fields in its request and 1 in its response")
}

func TestGenerationFailsOnABlobOutsideAStream(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		setBlob(field(t, message(t, protos, "common.proto", "WriteEnvelope"), "request_digest"), true)
	})
	expectProblem(t, testContractDir, files,
		"blob field orka.storage.v1.WriteEnvelope.request_digest is not the blob of a streaming RPC")
}

func TestGenerationMapsAnInlineRecordToTheRequest(t *testing.T) {
	m := realModel(t)
	var inline *rpcMethod
	for _, svc := range m.services {
		for _, method := range svc.methods {
			if method.name == "SaveArtifact" {
				inline = method
			}
		}
	}
	if inline == nil || inline.request == nil || inline.request.name != "SaveArtifactRequest" || inline.stream != streamUpload {
		t.Fatalf("SaveArtifact does not map its request record inline: %+v", inline)
	}
	contract := editedContract(t, "SaveArtifact(ctx context.Context, request SaveArtifactRequest) error",
		"SaveArtifact(ctx context.Context, request SaveArtifactRequest, overwrite bool) error")
	expectProblem(t, contract, wireFiles(), "parameter request of SaveArtifact has no field in SaveArtifactRequest")
}

func TestGenerationStreamsANestedList(t *testing.T) {
	m := realModel(t)
	shapes := map[string]streamShape{}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			shapes[method.name] = method.stream
		}
	}
	if shapes["GetSession"] != streamList || shapes["CreateSession"] != streamNone {
		t.Fatalf("GetSession streams %v and CreateSession %v; want a list stream and a unary call",
			shapes["GetSession"], shapes["CreateSession"])
	}
}

func TestGenerationStreamsMonitorPagesAndWritesRecordsBack(t *testing.T) {
	m := realModel(t)
	var monitors *service
	for _, svc := range m.services {
		if svc.name == "Monitors" {
			monitors = svc
		}
	}
	if monitors == nil {
		t.Fatal("no Monitors service")
	}
	lists, writeBacks := 0, 0
	for _, method := range monitors.methods {
		isList := strings.HasPrefix(method.name, "List")
		if isList != (method.stream == streamList) {
			t.Errorf("%s streams %v", method.name, method.stream)
		}
		if isList {
			lists++
			paths := listPaths(method.desc.Output(), nil, map[protoreflect.FullName]bool{})
			if len(paths) != 1 || len(method.results) != 2 || method.results[1].field.Kind() != protoreflect.StringKind {
				t.Errorf("%s streams %d lists and returns %d values; want one page and its next cursor",
					method.name, len(paths), len(method.results))
			}
		}
		takesRecord := false
		for _, param := range method.params {
			takesRecord = takesRecord || param.conv.kind == convRecordPointer
		}
		if takesRecord != (len(method.writeBacks) == 1) {
			t.Errorf("%s takes a record %v but writes back %d", method.name, takesRecord, len(method.writeBacks))
		}
		if takesRecord {
			writeBacks++
		}
	}
	if len(monitors.methods) != 46 || lists != 11 || writeBacks != 20 {
		t.Fatalf("Monitors has %d RPCs, %d list streams and %d write-backs; want 46, 11 and 20",
			len(monitors.methods), lists, writeBacks)
	}
}

func TestGenerationStreamsSecurityListsAndWritesRecordsBack(t *testing.T) {
	m := realModel(t)
	services := map[string]*service{}
	for _, svc := range m.services {
		services[svc.name] = svc
	}
	for _, tc := range []struct {
		service    string
		streamed   []string
		rpcs       int
		writeBacks int
	}{
		{"SecurityScans", []string{"ListScanRuns", "ListActiveScanRuns", "ListScanRunsPendingCancellation", "ListReviewSlices"}, 17, 7},
		{"SecurityFindings", []string{"ListFindings", "ListPatchProposals", "ListDroppedFindings"}, 14, 6},
		{"ScanIngestion", []string{"PreviewScanTaskIngestion"}, 2, 0},
	} {
		svc := services[tc.service]
		if svc == nil {
			t.Errorf("no %s service", tc.service)
			continue
		}
		writeBacks := 0
		for _, method := range svc.methods {
			if slices.Contains(tc.streamed, method.name) != (method.stream == streamList) {
				t.Errorf("%s streams %v", method.name, method.stream)
			}
			if method.stream == streamList {
				if paths := listPaths(method.desc.Output(), nil, map[protoreflect.FullName]bool{}); len(paths) != 1 {
					t.Errorf("%s streams %d lists; want one", method.name, len(paths))
				}
			}
			takesRecord := false
			for _, param := range method.params {
				takesRecord = takesRecord || param.conv.kind == convRecordPointer
			}
			if takesRecord != (len(method.writeBacks) == 1) {
				t.Errorf("%s takes a record %v but writes back %d", method.name, takesRecord, len(method.writeBacks))
			}
			if takesRecord {
				writeBacks++
			}
		}
		if len(svc.methods) != tc.rpcs || writeBacks != tc.writeBacks {
			t.Errorf("%s has %d RPCs and %d write-backs; want %d and %d",
				tc.service, len(svc.methods), writeBacks, tc.rpcs, tc.writeBacks)
		}
	}
}

func TestGenerationFailsOnARequestList(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		for _, field := range message(t, protos, "sessions.proto", "AppendMessagesRequest").GetField() {
			if field.GetName() == "messages" {
				if field.Options == nil {
					field.Options = &descriptorpb.FieldOptions{}
				}
				proto.SetExtension(field.Options, storagepb.E_List, true)
			}
		}
	})
	expectProblem(t, testContractDir, files,
		"orka.storage.v1.Sessions.AppendMessages marks request field orka.storage.v1.AppendMessagesRequest.messages as a list")
}

func TestGenerationStreamsNestedNativeSessionBlobs(t *testing.T) {
	m := realModel(t)
	shapes := map[string]streamShape{}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			shapes[method.name] = method.stream
		}
	}
	if shapes["ReadSessionTurnFinalizationBasis"] != streamDownload ||
		shapes["CommitSealedSessionTurnFinalization"] != streamUpload ||
		shapes["CreateSessionTurnRecord"] != streamNone {
		t.Fatalf("basis read streams %v, sealed commit %v and turn create %v; want a download, an upload and a unary call",
			shapes["ReadSessionTurnFinalizationBasis"], shapes["CommitSealedSessionTurnFinalization"],
			shapes["CreateSessionTurnRecord"])
	}
}

func blobBytesField(name string, number int32) *descriptorpb.FieldDescriptorProto {
	field := &descriptorpb.FieldDescriptorProto{Name: new(name), Number: new(number),
		JsonName: new(name), Type: descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum(),
		Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
	setBlob(field, true)
	return field
}

const artifactCreatedAt = "\tCreatedAt   time.Time `json:\"createdAt\"`\n}\n\ntype PlanState struct"

func TestGenerationStreamsItemBlobs(t *testing.T) {
	contract, err := loadContract(editedContract(t, artifactCreatedAt,
		"\tCreatedAt   time.Time `json:\"createdAt\"`\n\tPayload []byte `json:\"payload\"`\n}\n\ntype PlanState struct"))
	if err != nil {
		t.Fatal(err)
	}
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		metadata := message(t, protos, "artifacts.proto", "ArtifactMetadata")
		metadata.Field = append(metadata.Field, blobBytesField("payload", 5))
	})
	bulk := func(name string) (storagev1.MethodInfo, bool) {
		info, ok := storagev1.LookupMethod(name)
		if name == "ListArtifacts" {
			info.Class = storagev1.CallBulk
		}
		return info, ok
	}
	m, err := buildModel(contract, bulk, files, currentRevision(t))
	if err != nil {
		t.Fatal(err)
	}
	var list *rpcMethod
	for _, svc := range m.services {
		for _, method := range svc.methods {
			if method.name == "ListArtifacts" {
				list = method
			}
		}
	}
	if list == nil || list.stream != streamList || !list.itemBlobs {
		t.Fatalf("ListArtifacts does not stream a list whose items carry blobs: %+v", list)
	}
	outputs, err := render(m)
	if err != nil {
		t.Fatal(err)
	}
	if service := string(outputs["zz_generated.service.go"]); !strings.Contains(service,
		"return client.bulk.artifacts.ListArtifacts(ctx, wireRequest, opts...)") {
		t.Error("the client does not stream ListArtifacts on the bulk connection")
	}
}

func TestGenerationFailsOnInconsistentItemBlobs(t *testing.T) {
	files := editedWire(t, func(protos map[string]*descriptorpb.FileDescriptorProto) {
		metadata := message(t, protos, "artifacts.proto", "ArtifactMetadata")
		metadata.Field = append(metadata.Field, blobBytesField("payload", 5), blobBytesField("checksum", 6))
		response := message(t, protos, "artifacts.proto", "ListArtifactsResponse")
		response.Field = append(response.Field, blobBytesField("extra", 2))
	})
	expectProblem(t, testContractDir, files,
		"orka.storage.v1.Artifacts.ListArtifacts: the items of orka.storage.v1.ListArtifactsResponse.artifacts "+
			"carry 2 blob fields; an item carries at most one",
		"orka.storage.v1.Artifacts.ListArtifacts streams blobs in its lists' items, but the method catalog gives class",
		"orka.storage.v1.Artifacts.ListArtifacts has 0 blob fields in its request and 1 in its response")
}

func TestGenerationStreamsUsageLists(t *testing.T) {
	m := realModel(t)
	shapes := map[string]streamShape{}
	var load *rpcMethod
	for _, svc := range m.services {
		for _, method := range svc.methods {
			shapes[method.name] = method.stream
			if method.name == "LoadUsage" {
				load = method
			}
		}
	}
	for name, want := range map[string]streamShape{"LoadUsage": streamList, "ListUsageTasksInSessions": streamList,
		"ListTaskCounterObservations": streamList, "ListUsagePullRequestLinks": streamNone} {
		if shapes[name] != want {
			t.Errorf("%s streams %v; want %v", name, shapes[name], want)
		}
	}
	if load == nil {
		t.Fatal("LoadUsage has no RPC")
	}
	if lists := listPaths(load.desc.Output(), nil, map[protoreflect.FullName]bool{}); len(lists) != 5 {
		t.Fatalf("LoadUsage streams %d lists; want the report's five", len(lists))
	}
}

func TestGenerationStreamsSealedRecords(t *testing.T) {
	m := realModel(t)
	methods := map[string]*rpcMethod{}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			methods[method.name] = method
		}
	}
	for name, want := range map[string]streamShape{
		"ListSealedNativeSessions": streamList, "ListSealedAgentExecutionSnapshots": streamList,
		"ListAgentExecutionSnapshotMetadataBefore": streamList, "GetSealedNativeSession": streamDownload,
		"GetSealedAgentExecutionSnapshot": streamDownload, "SaveSealedNativeSession": streamUpload,
		"StageSealedNativeSessionImport": streamUpload, "CreateSealedAgentExecutionSnapshot": streamUpload,
		"CountAgentExecutionSnapshotReferences": streamNone,
	} {
		if method := methods[name]; method == nil || method.stream != want {
			t.Errorf("%s does not stream as %v", name, want)
		}
	}
	for name, want := range map[string]bool{
		"ListSealedNativeSessions": true, "ListSealedAgentExecutionSnapshots": true, "ListAgentExecutionSnapshotMetadataBefore": false,
	} {
		if method := methods[name]; method == nil || method.itemBlobs != want {
			t.Errorf("%s's items carry blobs: want %v", name, want)
		}
	}
}

func TestModelListsUnservedFamilies(t *testing.T) {
	m := realModel(t)
	stubs := map[string]string{}
	for _, method := range m.unserved {
		stubs[method.name] = method.family
	}
	for _, svc := range m.services {
		for _, method := range svc.methods {
			if family, ok := stubs[method.name]; ok {
				t.Errorf("method %s has an RPC and a stub for family %s", method.name, family)
			}
			if method.family == "" {
				t.Errorf("method %s has no family", method.name)
			}
		}
	}
	families := map[string]*family{}
	for _, fam := range m.families {
		families[fam.name] = fam
	}
	for name, familyName := range stubs {
		if fam, ok := families[familyName]; !ok || fam.since != 0 {
			t.Errorf("stub %s names family %s, which is not an unserved family", name, familyName)
		}
	}
	if fam := families["ArtifactStore"]; fam == nil || fam.since < 1 {
		t.Errorf("ArtifactStore is not wholly on the wire: %+v", fam)
	}
}
