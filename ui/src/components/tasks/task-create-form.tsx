import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useMemo, useRef, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Card } from '@/components/ui/card'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Badge } from '@/components/ui/badge'
import { Switch } from '@/components/ui/switch'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useCreateTask } from '@/hooks/use-tasks'
import { useAgentListAll } from '@/hooks/use-agents'
import { api } from '@/lib/api-client'
import { useUIStore } from '@/stores/ui'
import { toast } from 'sonner'
import { workspaceConfigSchema, type WorkspaceIntent } from '@/schemas/task'
import { agentRuntimeSchema } from '@/schemas/runtime'
import {
  sameWorkspaceRepositoryIdentity,
  validateWorkspaceRepositoryUrl,
  workspaceRepositoryIdentity,
  workspaceSubPathError,
} from '@/lib/workspace-repository'
import {
  workspacePublicationBranchError,
  workspaceSourceBranchError,
  workspaceSourceRefError,
} from '@/lib/workspace-source-ref'
import { builtInAgentRuntimeLabel } from '@/lib/agent-runtime'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { splitShellWords } from '@/lib/shell-words'
import { actionErrorMessage } from './action-error'
import { taskNameError } from './task-name'

function priorityError(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  if (!/^\d+$/.test(trimmed) || Number(trimmed) > 1000) return 'Priority must be a whole number from 0 to 1000.'
  return undefined
}

const goDuration = /^(?:(?:\d+(?:\.\d*)?|\.\d+)(?:ns|us|µs|μs|ms|s|m|h))+$/

function timeoutError(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  if (trimmed !== '0' && !goDuration.test(trimmed)) return 'Timeout must be a duration such as 90s, 30m, or 1h30m.'
  if (!/[1-9]/.test(trimmed)) return 'Timeout must be greater than zero, such as 90s, 30m, or 1h30m.'
  return undefined
}

function countLabel(count: number, noun: string) {
  return `${count} ${noun}${count === 1 ? '' : 's'}`
}

function optionalRepositoryIdentity(provider: string, id: string) {
  return provider.trim() && id.trim() ? { provider: provider.trim(), id: id.trim() } : undefined
}

function optionalCredentialReference(name: string, key: string) {
  const trimmedName = name.trim()
  if (!trimmedName) return undefined
  const trimmedKey = key.trim()
  return trimmedKey ? { name: trimmedName, key: trimmedKey } : { name: trimmedName }
}

function FormGroup({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-4">
      <p className="label-mono text-muted-foreground">{label}</p>
      {children}
    </div>
  )
}

export function TaskCreateForm({ initialType }: { initialType?: 'ai' | 'agent' | 'container' } = {}) {
  const navigate = useAppNavigate()
  const createTask = useCreateTask()
  const agentsQuery = useAgentListAll()
  const agentsProblem = loadProblem(agentsQuery.error, false)
  const agentsData = agentsQuery.error ? undefined : agentsQuery.data
  const namespace = useUIStore((s) => s.namespace)

  const [name, setName] = useState('')
  const [type, setType] = useState<string>(initialType ?? 'container')
  const [image, setImage] = useState('')
  const [command, setCommand] = useState('')
  const [provider, setProvider] = useState('')
  const [model, setModel] = useState('')
  const [prompt, setPrompt] = useState('')
  const [runtimeAgentSelection, setRuntimeAgentSelection] = useState<{ namespace: string; name: string } | null>(null)
  const setAgentRef = (name: string) => setRuntimeAgentSelection(name ? { namespace, name } : null)
  const [aiAgentSelection, setAIAgentSelection] = useState<{ namespace: string; name: string } | null>(null)
  const setAIAgentRef = (name: string) => setAIAgentSelection(name ? { namespace, name } : null)
  const [showAIModelOverrides, setShowAIModelOverrides] = useState(false)

  const [showAdvanced, setShowAdvanced] = useState(false)
  const [priority, setPriority] = useState('')
  const [timeout, setTimeout] = useState('')
  const [visitedFields, setVisitedFields] = useState<ReadonlySet<string>>(() => new Set())
  const [submitAttempted, setSubmitAttempted] = useState(false)
  const visitField = (field: string) => setVisitedFields((prev) => (prev.has(field) ? prev : new Set(prev).add(field)))
  const fieldError = (field: string, error: string | undefined) =>
    submitAttempted || visitedFields.has(field) ? error : undefined
  const submittingRef = useRef(false)

  const [showWorkspace, setShowWorkspace] = useState(false)
  const [workspaceIntent, setWorkspaceIntent] = useState<WorkspaceIntent>('read')
  const [gitRepo, setGitRepo] = useState('')
  const [sourceProvider, setSourceProvider] = useState('')
  const [sourceRepositoryID, setSourceRepositoryID] = useState('')
  const [branch, setBranch] = useState('')
  const [gitRef, setGitRef] = useState('')
  const [subPath, setSubPath] = useState('')
  const [readCredentialName, setReadCredentialName] = useState('')
  const [readCredentialKey, setReadCredentialKey] = useState('')
  const [publicationGitRepo, setPublicationGitRepo] = useState('')
  const [publicationProvider, setPublicationProvider] = useState('')
  const [publicationRepositoryID, setPublicationRepositoryID] = useState('')
  const [publicationReadCredentialName, setPublicationReadCredentialName] = useState('')
  const [publicationReadCredentialKey, setPublicationReadCredentialKey] = useState('')
  const [publicationCredentialName, setPublicationCredentialName] = useState('')
  const [publicationCredentialKey, setPublicationCredentialKey] = useState('')
  const [forgeCredentialName, setForgeCredentialName] = useState('')
  const [forgeCredentialKey, setForgeCredentialKey] = useState('')
  const [pushBranch, setPushBranch] = useState('')
  const [prBaseBranch, setPRBaseBranch] = useState('')
  const [createPR, setCreatePR] = useState(false)

  const dispatchableAgents = useMemo(
    () => (agentsData?.items ?? []).filter((agent) => agent.spec.runtime),
    [agentsData],
  )
  const inlineAgents = useMemo(
    () => (agentsData?.items ?? []).filter((agent) => !agent.spec.runtime),
    [agentsData],
  )
  const runtimeAgentCount = (agentsData?.items.length ?? 0) - inlineAgents.length
  const agentRef =
    runtimeAgentSelection &&
    runtimeAgentSelection.namespace === namespace &&
    (agentsData === undefined
      ? agentsQuery.isPending
      : dispatchableAgents.some((agent) => agent.metadata.name === runtimeAgentSelection.name))
      ? runtimeAgentSelection.name
      : ''
  const aiAgentRef =
    aiAgentSelection &&
    aiAgentSelection.namespace === namespace &&
    (agentsData === undefined
      ? agentsQuery.isPending
      : inlineAgents.some((agent) => agent.metadata.name === aiAgentSelection.name))
      ? aiAgentSelection.name
      : ''
  const selectedAIAgent = useMemo(
    () => inlineAgents.find((agent) => agent.metadata.name === aiAgentRef),
    [aiAgentRef, inlineAgents],
  )
  const agentProviderLocked = Boolean(selectedAIAgent?.spec.providerRef?.name)
  const parsedCommand = useMemo(() => splitShellWords(command), [command])
  const commandError = 'error' in parsedCommand ? parsedCommand.error : undefined
  const selectedAgent = useMemo(
    () => dispatchableAgents.find((agent) => agent.metadata.name === agentRef),
    [agentRef, dispatchableAgents],
  )

  const selectedRuntime = selectedAgent?.spec.runtime
  const selectedRuntimeLabel = selectedRuntime
    ? 'type' in selectedRuntime
      ? builtInAgentRuntimeLabel(selectedRuntime.type)
      : `AgentRuntime ${selectedRuntime.runtimeRef.name}`
    : undefined

  const nameError = taskNameError(name)
  const priorityIssue = priorityError(priority)
  const timeoutIssue = timeoutError(timeout)

  const handleSubmit = async (event: React.SubmitEvent) => {
    event.preventDefault()
    if (submittingRef.current) return
    submittingRef.current = true
    let created = false
    try {
      created = await submitTask()
    } finally {
      if (!created) submittingRef.current = false
    }
  }

  const submitTask = async (): Promise<boolean> => {
    setSubmitAttempted(true)
    if (nameError) return false
    if (priorityIssue || timeoutIssue) {
      setShowAdvanced(true)
      return false
    }
    const body: Record<string, unknown> = { name, namespace, type }

    if (type === 'container') {
      body.image = image
      if ('error' in parsedCommand) {
        toast.error(`Command is invalid: ${parsedCommand.error}`)
        return false
      }
      if (parsedCommand.words.length > 0) body.command = parsedCommand.words
    } else if (type === 'ai') {
      if (aiAgentRef) {
        body.agentRef = { name: aiAgentRef }
        const ai: Record<string, unknown> = { prompt }
        if (provider && !agentProviderLocked) ai.provider = provider
        if (model.trim()) ai.model = model.trim()
        body.ai = ai
      } else {
        if (!provider) {
          toast.error('Select an Agent or a Provider for the AI task')
          return false
        }
        body.ai = { provider, model, prompt }
      }
    } else if (type === 'agent') {
      body.agentRef = { name: agentRef }
      body.prompt = prompt

      const credentialInputs = [
        { label: 'Read credential', name: readCredentialName, key: readCredentialKey },
        ...(workspaceIntent === 'write'
          ? [
              { label: 'Publication read credential', name: publicationReadCredentialName, key: publicationReadCredentialKey },
              { label: 'Publication write credential', name: publicationCredentialName, key: publicationCredentialKey },
              { label: 'Forge credential', name: forgeCredentialName, key: forgeCredentialKey },
            ]
          : []),
      ]
      const credentialWithoutName = credentialInputs.find(({ name: credentialName, key }) => key.trim() && !credentialName.trim())
      if (credentialWithoutName) {
        toast.error(`${credentialWithoutName.label} Secret is required when a key is set`)
        return false
      }
      if (workspaceIntent === 'write' && !gitRepo.trim()) {
        toast.error('Source repository URL is required for write workspaces')
        return false
      }
      if (workspaceIntent === 'write' && !publicationCredentialName.trim()) {
        toast.error('Publication write credential Secret is required for write workspaces')
        return false
      }
      if (workspaceIntent === 'write' && createPR && !prBaseBranch.trim()) {
        toast.error('Pull request base branch is required when creating a pull request')
        return false
      }
      if (workspaceIntent === 'write' && createPR && !forgeCredentialName.trim()) {
        toast.error('Forge credential Secret is required when creating a pull request')
        return false
      }

      if (!gitRepo.trim()) {
        const dependentField = [
          { label: 'Source branch', value: branch },
          { label: 'Source ref', value: gitRef },
          { label: 'Source subpath', value: subPath },
          { label: 'Read credential Secret', value: readCredentialName },
          { label: 'Source repository provider', value: sourceProvider },
          { label: 'Source repository URL identity', value: sourceRepositoryID },
        ].find((field) => field.value.trim())
        if (dependentField) {
          toast.error(`${dependentField.label} requires a source repository URL`)
          return false
        }
      }
      if (gitRef.trim()) {
        const refError = workspaceSourceRefError(gitRef.trim())
        if (refError) {
          toast.error(`Source ref is invalid: ${refError}`)
          return false
        }
      }
      if (branch.trim()) {
        const branchError = workspaceSourceBranchError(branch.trim())
        if (branchError) {
          toast.error(`Source branch is invalid: ${branchError}`)
          return false
        }
      }
      if (subPath.trim()) {
        const subPathError = workspaceSubPathError(subPath)
        if (subPathError) {
          toast.error(`Source subpath is invalid: ${subPathError}`)
          return false
        }
      }

      const sourceRepoResult = validateWorkspaceRepositoryUrl('Source repository URL', gitRepo)
      if ('error' in sourceRepoResult) {
        toast.error(sourceRepoResult.error)
        return false
      }
      const publicationRepoResult = validateWorkspaceRepositoryUrl('Publication repository URL', publicationGitRepo)
      if ('error' in publicationRepoResult) {
        toast.error(publicationRepoResult.error)
        return false
      }

      const identityError = (label: string, provider: string, id: string, canonicalUrl: string): string | null => {
        if (!provider.trim() && !id.trim()) return null
        if (provider.trim().toLowerCase() !== 'github') return `${label} provider must be github`
        const derived = workspaceRepositoryIdentity(canonicalUrl)
        if (!derived) return `${label} identity requires a valid repository URL`
        if (!sameWorkspaceRepositoryIdentity(id, derived)) {
          return `${label} identity must match the canonical credential-free URL identity "${derived}"`
        }
        return null
      }
      const sourceIdentityError = identityError('Source repository', sourceProvider, sourceRepositoryID, sourceRepoResult.url)
      if (sourceIdentityError) {
        toast.error(sourceIdentityError)
        return false
      }
      if (workspaceIntent === 'write') {
        const publicationIdentityError = identityError(
          'Publication repository',
          publicationProvider,
          publicationRepositoryID,
          publicationRepoResult.url || sourceRepoResult.url,
        )
        if (publicationIdentityError) {
          toast.error(publicationIdentityError)
          return false
        }
        for (const field of [
          { label: 'Publication branch', value: pushBranch },
          { label: 'Pull request base branch', value: prBaseBranch },
        ]) {
          const value = field.value.trim()
          const branchError = value ? workspacePublicationBranchError(value) : undefined
          if (branchError) {
            toast.error(`${field.label} is invalid: ${branchError}`)
            return false
          }
        }
      }

      const workspace: Record<string, unknown> = { intent: workspaceIntent }
      if (sourceRepoResult.url) workspace.gitRepo = sourceRepoResult.url
      const sourceRepository = optionalRepositoryIdentity(sourceProvider, sourceRepositoryID)
      if (sourceRepository) workspace.sourceRepository = sourceRepository
      if (branch.trim()) workspace.branch = branch.trim()
      if (gitRef.trim()) workspace.ref = gitRef.trim()
      if (subPath.trim()) workspace.subPath = subPath.trim()
      const readCredentialRef = optionalCredentialReference(readCredentialName, readCredentialKey)
      if (readCredentialRef) workspace.readCredentialRef = readCredentialRef

      if (workspaceIntent === 'write') {
        if (publicationRepoResult.url) workspace.publicationGitRepo = publicationRepoResult.url
        const publicationRepository = optionalRepositoryIdentity(publicationProvider, publicationRepositoryID)
        if (publicationRepository) workspace.publicationRepository = publicationRepository
        const publicationReadCredentialRef = optionalCredentialReference(
          publicationReadCredentialName,
          publicationReadCredentialKey,
        )
        if (publicationReadCredentialRef) workspace.publicationReadCredentialRef = publicationReadCredentialRef
        const publicationCredentialRef = optionalCredentialReference(publicationCredentialName, publicationCredentialKey)
        if (publicationCredentialRef) workspace.publicationCredentialRef = publicationCredentialRef
        const forgeCredentialRef = optionalCredentialReference(forgeCredentialName, forgeCredentialKey)
        if (forgeCredentialRef) workspace.forgeCredentialRef = forgeCredentialRef
        if (pushBranch.trim()) workspace.pushBranch = pushBranch.trim()
        if (prBaseBranch.trim()) workspace.prBaseBranch = prBaseBranch.trim()
        if (createPR) workspace.createPR = true
      }
      if (Object.keys(workspace).length > 1) {
        const workspaceResult = workspaceConfigSchema.safeParse(workspace)
        if (!workspaceResult.success) {
          toast.error(workspaceResult.error.issues[0]?.message ?? 'Invalid workspace configuration')
          return false
        }
        body.workspace = workspaceResult.data
      }

      if (selectedRuntime && 'runtimeRef' in selectedRuntime) {
        const runtimeName = selectedRuntime.runtimeRef.name
        let registeredRuntime
        try {
          registeredRuntime = agentRuntimeSchema.parse(
            await api.get<unknown>(`/agent-runtimes/${encodeURIComponent(runtimeName)}`, { namespace }),
          )
        } catch (err) {
          toast.error(`Failed to load AgentRuntime ${runtimeName}: ${err instanceof Error ? err.message : 'Unknown error'}`)
          return false
        }
        const mcpPolicy = registeredRuntime.spec.capabilities.mcpPolicy
        if (!mcpPolicy) {
          toast.error(`AgentRuntime ${runtimeName} must define capabilities.mcpPolicy before orka.harness.v2 Task dispatch`)
          return false
        }
        const profileIntent = registeredRuntime.spec.capabilities.profile.workspaceIntent
        if (profileIntent !== workspaceIntent) {
          toast.error(`AgentRuntime ${runtimeName} profile workspace intent "${profileIntent}" does not match Task intent "${workspaceIntent}"`)
          return false
        }
        body.agentRuntime = {
          allowedTools: [...mcpPolicy.allowedTools],
        }
      }
    }

    if (priority.trim()) body.priority = Number(priority.trim())
    if (timeout.trim()) body.timeout = timeout.trim()

    try {
      const created = await createTask.mutateAsync(body)
      toast.success('Task created')
      const createdName = created?.metadata?.name
      if (createdName) {
        void navigate({ to: '/tasks/$taskId', params: { taskId: createdName } })
      } else {
        void navigate({ to: '/tasks' })
      }
      return true
    } catch (err) {
      toast.error(actionErrorMessage('Failed to create task', err))
      return false
    }
  }

  return (
    <Page>
      <div className="mx-auto flex w-full max-w-[720px] min-w-0 flex-col gap-8">
      <PageHeader
        breadcrumb={
          <>
            <Link to="/tasks" className="font-medium hover:text-foreground">Tasks</Link>
            <span aria-hidden="true">/</span>
            <span>New</span>
          </>
        }
        title="Create task"
        description="Create a new task for execution."
      />
      <Card className="gap-0 p-5 min-[700px]:p-7">
          <form onSubmit={handleSubmit} className="flex flex-col gap-7">
            <FormGroup label="Task">
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="task-name" className="text-[13px] font-semibold">Name</label>
                <Input
                  id="task-name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  onBlur={() => visitField('name')}
                  placeholder="e.g. nightly-report"
                  required
                  aria-invalid={fieldError('name', nameError) ? true : undefined}
                  aria-describedby={fieldError('name', nameError) ? 'task-name-error' : undefined}
                />
                {fieldError('name', nameError) && (
                  <p id="task-name-error" className="text-[13px] text-destructive" role="alert">{nameError}</p>
                )}
              </div>
              <div className="space-y-2">
                <label htmlFor="task-type" className="text-[13px] font-semibold">Type</label>
                <Select value={type} onValueChange={setType}>
                  <SelectTrigger id="task-type"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="container">Container</SelectItem>
                    <SelectItem value="ai">AI</SelectItem>
                    <SelectItem value="agent">Agent</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>
            </FormGroup>

            {type === 'container' && (
              <FormGroup label="Container">
                <div className="space-y-2">
                  <label htmlFor="task-image" className="text-[13px] font-semibold">Image</label>
                  <Input id="task-image" value={image} onChange={(e) => setImage(e.target.value)} placeholder="e.g. alpine:3.20" required />
                </div>
                <div className="space-y-2">
                  <label htmlFor="task-command" className="text-[13px] font-semibold">Command</label>
                  <Input
                    id="task-command"
                    value={command}
                    onChange={(e) => setCommand(e.target.value)}
                    placeholder={'sh -c "echo hello world"'}
                    aria-invalid={commandError ? true : undefined}
                    aria-describedby="task-command-help"
                  />
                  {commandError ? (
                    <p id="task-command-help" className="text-[13px] text-destructive" role="alert">{commandError}</p>
                  ) : (
                    <p id="task-command-help" className="text-[13px] text-muted-foreground">
                      Split like a shell: quote arguments that contain spaces, e.g. <code>sh -c "echo hello world"</code> runs <code>["sh", "-c", "echo hello world"]</code>. Backslashes escape the next character.
                    </p>
                  )}
                </div>
              </FormGroup>
            )}

            {type === 'ai' && (
              <FormGroup label="AI">
                <div className="space-y-2">
                  <label htmlFor="ai-agent" className="text-[13px] font-semibold">Agent</label>
                  <Select
                    value={aiAgentRef || '__none__'}
                    onValueChange={(value) => {
                      const next = value === '__none__' ? '' : value
                      setAIAgentRef(next)
                      if (next) {
                        setProvider('')
                        setModel('')
                        setShowAIModelOverrides(false)
                      }
                    }}
                    disabled={inlineAgents.length === 0}
                  >
                    <SelectTrigger id="ai-agent" aria-label="AI agent" className="max-w-full">
                      <span className="min-w-0 truncate"><SelectValue placeholder="Select an agent (optional)" /></span>
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="__none__">No agent — configure provider inline</SelectItem>
                      {inlineAgents.map((agent) => (
                        <SelectItem key={agent.metadata.name} value={agent.metadata.name}>
                          {agent.metadata.name}
                          {agent.spec.model?.provider && ` (${agent.spec.model.provider}${agent.spec.model.name ? ` / ${agent.spec.model.name}` : ''})`}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <p className="text-[13px] text-muted-foreground">
                    {agentsProblem ? (
                      <span role="alert" className="text-destructive">{loadProblemText('agents', agentsProblem)} </span>
                    ) : agentsQuery.isLoading ? 'Loading agents…' : inlineAgents.length === 0
                      ? 'No native AI Agents found in this namespace; the provider must be configured inline.'
                      : 'Agents supply the provider credentials, model, system prompt, and tools for native AI tasks.'}
                    {runtimeAgentCount > 0 && ' Agents with a built-in CLI runtime are hidden because they run as Agent tasks.'}
                  </p>
                </div>

                {selectedAIAgent && (
                  <div className="rounded-md border border-border bg-well p-3 text-sm" data-testid="ai-agent-info-card">
                    <div className="font-medium">{selectedAIAgent.metadata.name}</div>
                    <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-muted-foreground">
                      {selectedAIAgent.spec.providerRef?.name && <span>Provider CRD {selectedAIAgent.spec.providerRef.name}</span>}
                      {selectedAIAgent.spec.model?.provider && <span>{selectedAIAgent.spec.model.provider}</span>}
                      {selectedAIAgent.spec.model?.name && <span>{selectedAIAgent.spec.model.name}</span>}
                      {selectedAIAgent.spec.tools?.length ? <span>{countLabel(selectedAIAgent.spec.tools.length, 'tool')}</span> : null}
                    </div>
                  </div>
                )}

                {aiAgentRef ? (
                  <button
                    type="button"
                    onClick={() => setShowAIModelOverrides(!showAIModelOverrides)}
                    className="flex min-h-9 items-center gap-1.5 self-start text-sm font-semibold text-muted-foreground hover:text-foreground"
                    aria-expanded={showAIModelOverrides}
                    aria-controls="ai-model-overrides"
                  >
                    {showAIModelOverrides ? '▼' : '▶'} Provider / model overrides (optional)
                  </button>
                ) : null}

                {(!aiAgentRef || showAIModelOverrides) && (
                  <div
                    id={aiAgentRef ? 'ai-model-overrides' : undefined}
                    className={`grid gap-4 md:grid-cols-2 ${aiAgentRef ? 'border-l-2 border-border pl-4' : ''}`}
                  >
                    {agentProviderLocked ? (
                      <div className="space-y-2">
                        <p className="text-[13px] font-semibold">Provider</p>
                        <p className="text-[13px] text-muted-foreground" data-testid="ai-provider-locked">
                          Fixed by the Agent&apos;s Provider CRD ({selectedAIAgent?.spec.providerRef?.name}); only the model can be overridden.
                        </p>
                      </div>
                    ) : (
                      <div className="space-y-2">
                        <label htmlFor="ai-provider" className="text-[13px] font-semibold">Provider</label>
                        <Select value={provider} onValueChange={setProvider}>
                          <SelectTrigger id="ai-provider" aria-label="AI provider"><SelectValue placeholder={aiAgentRef ? 'Agent default' : 'Select provider'} /></SelectTrigger>
                          <SelectContent>
                            <SelectItem value="anthropic">Anthropic</SelectItem>
                            <SelectItem value="openai">OpenAI</SelectItem>
                          </SelectContent>
                        </Select>
                        {!aiAgentRef && (
                          <p className="text-[13px] text-muted-foreground">
                            Inline providers read their API key from the Task namespace; pick an Agent to use a Provider CRD instead.
                          </p>
                        )}
                      </div>
                    )}
                    <div className="space-y-2">
                      <label htmlFor="task-model" className="text-[13px] font-semibold">Model</label>
                      <Input id="task-model" value={model} onChange={(e) => setModel(e.target.value)} placeholder={aiAgentRef ? 'Agent default' : 'claude-sonnet-4-20250514'} />
                    </div>
                  </div>
                )}
                <div className="space-y-2">
                  <label htmlFor="ai-prompt" className="text-[13px] font-semibold">Prompt</label>
                  <textarea
                    id="ai-prompt"
                    className="flex min-h-32 w-full rounded-md border-[1.5px] border-foreground bg-transparent px-3 py-2 text-sm outline-none placeholder:text-muted-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                    value={prompt}
                    onChange={(e) => setPrompt(e.target.value)}
                    placeholder="What should the model do?"
                    required
                  />
                </div>
              </FormGroup>
            )}

            {type === 'agent' && (
              <FormGroup label="Agent">
                <div className="space-y-2">
                  <label htmlFor="agent-ref" className="text-[13px] font-semibold">Agent reference</label>
                  <Select value={agentRef} onValueChange={setAgentRef} disabled={dispatchableAgents.length === 0}>
                    <SelectTrigger id="agent-ref" className="max-w-full">
                      <span className="min-w-0 truncate"><SelectValue placeholder="Select an agent" /></span>
                    </SelectTrigger>
                    <SelectContent>
                      {dispatchableAgents.map((agent) => (
                        <SelectItem key={agent.metadata.name} value={agent.metadata.name}>
                          {agent.metadata.name}
                          {agent.spec.runtime && ` (${ 'type' in agent.spec.runtime ? builtInAgentRuntimeLabel(agent.spec.runtime.type) : agent.spec.runtime.runtimeRef.name })`}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {agentsProblem ? (
                    <p role="alert" className="text-[13px] text-destructive">{loadProblemText('agents', agentsProblem)}</p>
                  ) : agentsData && dispatchableAgents.length === 0 && (
                    <p className="text-[13px] text-muted-foreground">No Agents with a runtime found in this namespace.</p>
                  )}
                </div>

                {selectedAgent && (
                  <div className="rounded-md border border-border bg-well p-3 text-sm" data-testid="agent-info-card">
                    <div className="flex items-center gap-2 font-medium">
                      {selectedAgent.metadata.name}
                      {selectedRuntimeLabel && <Badge variant="secondary">{selectedRuntimeLabel}</Badge>}
                    </div>
                    <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-muted-foreground">
                      {selectedAgent.spec.model?.provider && <span>{selectedAgent.spec.model.provider}</span>}
                      {selectedAgent.spec.model?.name && <span>{selectedAgent.spec.model.name}</span>}
                      {selectedAgent.spec.coordination?.enabled && <Badge variant="outline">Coordination</Badge>}
                      {selectedAgent.spec.tools?.length ? <span>{countLabel(selectedAgent.spec.tools.length, 'tool')}</span> : null}
                    </div>
                  </div>
                )}

                <div className="space-y-2">
                  <label htmlFor="agent-prompt" className="text-[13px] font-semibold">Prompt</label>
                  <textarea
                    id="agent-prompt"
                    className="flex min-h-32 w-full rounded-md border-[1.5px] border-foreground bg-transparent px-3 py-2 text-sm outline-none placeholder:text-muted-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                    value={prompt}
                    onChange={(e) => setPrompt(e.target.value)}
                    placeholder="What should the agent do?"
                    required
                  />
                </div>
              </FormGroup>
            )}

            <button
              type="button"
              onClick={() => setShowAdvanced(!showAdvanced)}
              className="flex min-h-9 items-center gap-1.5 self-start text-sm font-semibold text-muted-foreground hover:text-foreground"
              aria-expanded={showAdvanced}
              aria-controls="task-advanced-options"
            >
              {showAdvanced ? '▼' : '▶'} Advanced options
            </button>

            {showAdvanced && (
              <div id="task-advanced-options" className="space-y-4 border-l-2 border-border pl-4">
                <div className="grid gap-4 md:grid-cols-2">
                  <div className="space-y-2">
                    <label htmlFor="task-priority" className="text-[13px] font-semibold">Priority</label>
                    <Input
                      id="task-priority"
                      type="number"
                      min={0}
                      max={1000}
                      value={priority}
                      onChange={(e) => setPriority(e.target.value)}
                      onBlur={() => visitField('priority')}
                      placeholder="500"
                      aria-invalid={fieldError('priority', priorityIssue) ? true : undefined}
                      aria-describedby={fieldError('priority', priorityIssue) ? 'task-priority-error' : undefined}
                    />
                    {fieldError('priority', priorityIssue) && (
                      <p id="task-priority-error" className="text-[13px] text-destructive" role="alert">{priorityIssue}</p>
                    )}
                  </div>
                  <div className="space-y-2">
                    <label htmlFor="task-timeout" className="text-[13px] font-semibold">Timeout</label>
                    <Input
                      id="task-timeout"
                      value={timeout}
                      onChange={(e) => setTimeout(e.target.value)}
                      onBlur={() => visitField('timeout')}
                      placeholder="30m"
                      aria-invalid={fieldError('timeout', timeoutIssue) ? true : undefined}
                      aria-describedby={fieldError('timeout', timeoutIssue) ? 'task-timeout-error' : undefined}
                    />
                    {fieldError('timeout', timeoutIssue) && (
                      <p id="task-timeout-error" className="text-[13px] text-destructive" role="alert">{timeoutIssue}</p>
                    )}
                  </div>
                </div>

                {type === 'agent' && (
                  <>
                    <button
                      type="button"
                      onClick={() => setShowWorkspace(!showWorkspace)}
                      className="flex min-h-9 items-center gap-1.5 self-start text-sm font-semibold text-muted-foreground hover:text-foreground"
                      aria-expanded={showWorkspace}
                      aria-controls="task-workspace-policy"
                    >
                      {showWorkspace ? '▼' : '▶'} Workspace policy
                    </button>
                    {showWorkspace && (
                      <div id="task-workspace-policy" className="space-y-5 rounded-md border border-border bg-well p-4">
                        <div className="space-y-2">
                          <label htmlFor="workspace-intent" className="text-[13px] font-semibold">Workspace intent</label>
                          <Select
                            value={workspaceIntent}
                            onValueChange={(value) => {
                              const intent = value as WorkspaceIntent
                              setWorkspaceIntent(intent)
                              if (intent === 'read') setCreatePR(false)
                            }}
                          >
                            <SelectTrigger id="workspace-intent"><SelectValue /></SelectTrigger>
                            <SelectContent>
                              <SelectItem value="read">Read — verified workspace must remain unchanged</SelectItem>
                              <SelectItem value="write">Write — produce a validated publication artifact</SelectItem>
                            </SelectContent>
                          </Select>
                        </div>

                        <div className="grid gap-4 md:grid-cols-2">
                          <div className="space-y-2">
                            <label htmlFor="workspace-source-url" className="text-[13px] font-semibold">Source repository URL</label>
                            <Input id="workspace-source-url" value={gitRepo} onChange={(e) => setGitRepo(e.target.value)} placeholder="https://github.com/org/repo" required={workspaceIntent === 'write'} />
                          </div>
                          <div className="space-y-2">
                            <label htmlFor="workspace-read-credential" className="text-[13px] font-semibold">Read credential Secret</label>
                            <Input id="workspace-read-credential" value={readCredentialName} onChange={(e) => setReadCredentialName(e.target.value)} placeholder="source-read" />
                          </div>
                          <div className="space-y-2">
                            <label htmlFor="workspace-read-credential-key" className="text-[13px] font-semibold">Read credential key</label>
                            <Input id="workspace-read-credential-key" value={readCredentialKey} onChange={(e) => setReadCredentialKey(e.target.value)} placeholder="token (default)" />
                          </div>
                        </div>
                        <div className="grid gap-4 md:grid-cols-2">
                          <div className="space-y-2">
                            <label htmlFor="source-provider" className="text-[13px] font-semibold">Source repository provider</label>
                            <Input id="source-provider" value={sourceProvider} onChange={(e) => setSourceProvider(e.target.value)} placeholder="github" />
                          </div>
                          <div className="space-y-2">
                            <label htmlFor="source-repository-id" className="text-[13px] font-semibold">Source repository URL identity</label>
                            <Input id="source-repository-id" value={sourceRepositoryID} onChange={(e) => setSourceRepositoryID(e.target.value)} placeholder="github.com/org/repo" />
                            <p className="text-[13px] text-muted-foreground">Use the normalized credential-free URL identity, not a GitHub node ID.</p>
                          </div>
                        </div>
                        <div className="grid gap-4 md:grid-cols-3">
                          <div className="space-y-2">
                            <label htmlFor="workspace-branch" className="text-[13px] font-semibold">Source branch</label>
                            <Input id="workspace-branch" value={branch} onChange={(e) => setBranch(e.target.value)} placeholder="main" />
                          </div>
                          <div className="space-y-2">
                            <label htmlFor="workspace-ref" className="text-[13px] font-semibold">Source ref</label>
                            <Input id="workspace-ref" value={gitRef} onChange={(e) => setGitRef(e.target.value)} placeholder="commit, tag, or ref" />
                          </div>
                          <div className="space-y-2">
                            <label htmlFor="workspace-subpath" className="text-[13px] font-semibold">Subpath</label>
                            <Input id="workspace-subpath" value={subPath} onChange={(e) => setSubPath(e.target.value)} placeholder="services/api" />
                          </div>
                        </div>

                        {workspaceIntent === 'write' && (
                          <div className="space-y-4 border-t border-border pt-4">
                            <div>
                              <p className="text-[13px] font-semibold">Publication</p>
                              <p className="text-[13px] text-muted-foreground">A clean-room publisher prepares, pushes with exact-ref CAS, and independently verifies the branch.</p>
                            </div>
                            <div className="grid gap-4 md:grid-cols-2">
                              <div className="space-y-2">
                                <label htmlFor="publication-url" className="text-[13px] font-semibold">Publication repository URL</label>
                                <Input id="publication-url" value={publicationGitRepo} onChange={(e) => setPublicationGitRepo(e.target.value)} placeholder="https://github.com/org/repo" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="publication-read-credential" className="text-[13px] font-semibold">Publication read credential Secret</label>
                                <Input id="publication-read-credential" value={publicationReadCredentialName} onChange={(e) => setPublicationReadCredentialName(e.target.value)} placeholder="target-read" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="publication-read-credential-key" className="text-[13px] font-semibold">Publication read credential key</label>
                                <Input id="publication-read-credential-key" value={publicationReadCredentialKey} onChange={(e) => setPublicationReadCredentialKey(e.target.value)} placeholder="token (default)" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="publication-write-credential" className="text-[13px] font-semibold">Publication write credential Secret</label>
                                <Input id="publication-write-credential" value={publicationCredentialName} onChange={(e) => setPublicationCredentialName(e.target.value)} placeholder="target-write" required={workspaceIntent === 'write'} />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="publication-write-credential-key" className="text-[13px] font-semibold">Publication write credential key</label>
                                <Input id="publication-write-credential-key" value={publicationCredentialKey} onChange={(e) => setPublicationCredentialKey(e.target.value)} placeholder="token (default)" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="forge-credential" className="text-[13px] font-semibold">Forge credential Secret</label>
                                <Input id="forge-credential" value={forgeCredentialName} onChange={(e) => setForgeCredentialName(e.target.value)} placeholder="forge-api" required={workspaceIntent === 'write' && createPR} />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="forge-credential-key" className="text-[13px] font-semibold">Forge credential key</label>
                                <Input id="forge-credential-key" value={forgeCredentialKey} onChange={(e) => setForgeCredentialKey(e.target.value)} placeholder="token (default)" />
                              </div>
                            </div>
                            <p className="text-[13px] text-muted-foreground">Only Secret names and keys are submitted. Secret values are never shown in this form.</p>
                            <div className="grid gap-4 md:grid-cols-2">
                              <div className="space-y-2">
                                <label htmlFor="publication-provider" className="text-[13px] font-semibold">Publication provider</label>
                                <Input id="publication-provider" value={publicationProvider} onChange={(e) => setPublicationProvider(e.target.value)} placeholder="github" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="publication-repository-id" className="text-[13px] font-semibold">Publication repository URL identity</label>
                                <Input id="publication-repository-id" value={publicationRepositoryID} onChange={(e) => setPublicationRepositoryID(e.target.value)} placeholder="github.com/org/repo" />
                                <p className="text-[13px] text-muted-foreground">Use the normalized credential-free URL identity, not a GitHub node ID.</p>
                              </div>
                            </div>
                            <div className="grid gap-4 md:grid-cols-2">
                              <div className="space-y-2">
                                <label htmlFor="push-branch" className="text-[13px] font-semibold">Publication branch</label>
                                <Input id="push-branch" value={pushBranch} onChange={(e) => setPushBranch(e.target.value)} placeholder="Leave empty for an Orka-owned branch" />
                              </div>
                              <div className="space-y-2">
                                <label htmlFor="pr-base-branch" className="text-[13px] font-semibold">Pull request base branch</label>
                                <Input id="pr-base-branch" value={prBaseBranch} onChange={(e) => setPRBaseBranch(e.target.value)} placeholder="main" required={workspaceIntent === 'write' && createPR} />
                              </div>
                            </div>
                            <div className="flex items-center gap-2">
                              <Switch id="create-pr" checked={createPR} onCheckedChange={setCreatePR} />
                              <label htmlFor="create-pr" className="text-[13px] font-semibold">Reconcile a pull request after verified publication</label>
                            </div>
                          </div>
                        )}
                      </div>
                    )}
                  </>
                )}
              </div>
            )}

            <div className="flex flex-wrap gap-2">
              <Button type="submit" disabled={createTask.isPending}>
                {createTask.isPending ? 'Creating...' : 'Create task'}
              </Button>
              <Button type="button" variant="outline" onClick={() => void navigate({ to: '/tasks' })}>
                Cancel
              </Button>
            </div>
          </form>
      </Card>
      </div>
    </Page>
  )
}
