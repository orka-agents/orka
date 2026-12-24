package acp

type SessionCreationStage struct {
	name string
}

const sessionCreationFailurePrefix = "runtime session failed during "

func (s SessionCreationStage) String() string { return s.name }

func (s SessionCreationStage) FailureMessage() string { return sessionCreationFailurePrefix + s.name }

var sessionCreationFailureMessages = map[string]struct{}{}

func sessionCreationStage(name string) SessionCreationStage {
	stage := SessionCreationStage{name: name}
	sessionCreationFailureMessages[stage.FailureMessage()] = struct{}{}
	return stage
}

func IsSessionCreationFailureMessage(message string) bool {
	_, known := sessionCreationFailureMessages[message]
	return known
}

var (
	SessionStageAzureGatewaySetup                     = sessionCreationStage("Azure gateway setup")
	SessionStageIdentityAllocation                    = sessionCreationStage("identity allocation")
	SessionStageMCPProxySetup                         = sessionCreationStage("MCP proxy setup")
	SessionStageBaselineReconstructionCapture         = sessionCreationStage("baseline reconstruction capture")
	SessionStageBaselineReconstructionCleanup         = sessionCreationStage("baseline reconstruction cleanup")
	SessionStageBaselineReconstructionMaterialization = sessionCreationStage("baseline reconstruction materialization")
	SessionStageBaselineReconstructionReadOnlyModes   = sessionCreationStage("baseline reconstruction read-only modes")
	SessionStageBaselineReconstructionRoot            = sessionCreationStage("baseline reconstruction root")
	SessionStageDurableResumeVerification             = sessionCreationStage("durable resume verification")
	SessionStageDurableWorkspaceCommit                = sessionCreationStage("durable workspace commit")
	SessionStageDurableWorkspaceOwnershipFinalization = sessionCreationStage("durable workspace ownership finalization")
	SessionStageDurableWorkspaceOwnershipReclaim      = sessionCreationStage("durable workspace ownership reclaim")
	SessionStageDurableWorkspacePendingMark           = sessionCreationStage("durable workspace pending mark")
	SessionStageDurableWorkspacePreparation           = sessionCreationStage("durable workspace preparation")
	SessionStageDurableWorkspaceTransition            = sessionCreationStage("durable workspace transition")
	SessionStageDurableWorkspaceTransitionRecord      = sessionCreationStage("durable workspace transition record")
	SessionStageDurableWorkspaceTransitionStaging     = sessionCreationStage("durable workspace transition staging")
	SessionStageMergeWorkspaceCapture                 = sessionCreationStage("merge workspace capture")
	SessionStageNativeCreateFilesystemCleanup         = sessionCreationStage("native create filesystem cleanup")
	SessionStageNativeSessionCompatibility            = sessionCreationStage("native session compatibility")
	SessionStageNativeSessionInstallation             = sessionCreationStage("native session installation")
	SessionStageNativeSessionJournalInspection        = sessionCreationStage("native session journal inspection")
	SessionStageNativeSessionSize                     = sessionCreationStage("native session size")
	SessionStageNativeSessionValidation               = sessionCreationStage("native session validation")
	SessionStageOwnershipFinalization                 = sessionCreationStage("ownership finalization")
	SessionStagePathPreparation                       = sessionCreationStage("path preparation")
	SessionStageProtectedInstructionProjection        = sessionCreationStage("protected instruction projection")
	SessionStageProviderAdapterInitialization         = sessionCreationStage("provider adapter initialization")
	SessionStageProviderEnvironmentSetup              = sessionCreationStage("provider environment setup")
	SessionStageProviderHomePreparation               = sessionCreationStage("provider home preparation")
	SessionStageProviderProxySetup                    = sessionCreationStage("provider proxy setup")
	SessionStageProviderSessionProjection             = sessionCreationStage("provider session projection")
	SessionStageReadOnlyWorkspaceProtection           = sessionCreationStage("read-only workspace protection")
	SessionStageSkillProjection                       = sessionCreationStage("skill projection")
	SessionStageToolboxLoginProfile                   = sessionCreationStage("toolbox login profile")
	SessionStageWorkspaceBaselineCapture              = sessionCreationStage("workspace baseline capture")
	SessionStageWorkspaceIdentity                     = sessionCreationStage("workspace identity")
	SessionStageWorkspaceMaterialization              = sessionCreationStage("workspace materialization")
	SessionStageWorkspaceReadOnlyModes                = sessionCreationStage("workspace read-only modes")
	SessionStageWorkspaceValidation                   = sessionCreationStage("workspace validation")
)
