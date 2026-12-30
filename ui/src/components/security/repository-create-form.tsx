import { useAppNavigate } from '@/hooks/use-app-navigate'
import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SecretNameField } from '@/components/ui/secret-name-field'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { useCreateRepositoryScan } from '@/hooks/use-security'
import { useAgentListAll } from '@/hooks/use-agents'
import { everyScheduleError, isCredentialFreeGitHubRepositoryURL, isCronSchedule } from '@/lib/repository-form-validation'
import { useNamespacedState } from '@/hooks/use-namespaced-state'
import { loadProblem, loadProblemText } from '@/lib/load-problem'
import { useUIStore } from '@/stores/ui'
import type { Agent } from '@/schemas/agent'

const noPatchAgent = '__none__'

function hasRuntime(agent: Agent) {
  const runtime = agent.spec.runtime
  return Boolean(runtime && ('type' in runtime ? runtime.type : runtime.runtimeRef))
}

function FormGroup({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-4">
      <p className="label-mono text-muted-foreground">{label}</p>
      {children}
    </div>
  )
}

export function RepositoryCreateForm() {
  const navigate = useAppNavigate()
  const namespace = useUIStore((s) => s.namespace)
  const setNamespace = useUIStore((s) => s.setNamespace)
  const createRepository = useCreateRepositoryScan()
  const { data: agents, isLoading: agentsLoading, error: agentsError } = useAgentListAll()
  const agentsProblem = loadProblem(agentsError, agents !== undefined)
  const namespaceAgentCount = agents?.items.length ?? 0
  const currentAgents = (agentsProblem ? [] : agents?.items ?? []).filter(hasRuntime)
  const shouldCheckSystemAgents = namespace !== 'orka-system' && !agentsProblem && currentAgents.length === 0
  const { data: systemAgents } = useAgentListAll({ namespace: 'orka-system', enabled: shouldCheckSystemAgents })
  const systemAgentCount = (systemAgents?.items ?? []).filter(hasRuntime).length
  const noAgentsInNamespace = !agentsLoading && currentAgents.length === 0

  const [name, setName] = useState('')
  const [repoURL, setRepoURL] = useState('')
  const [branch, setBranch] = useState('main')
  const [subPath, setSubPath] = useState('')
  const [schedule, setSchedule] = useState('0 */6 * * *')
  const [historyDays, setHistoryDays] = useState('30')
  const [validationMode, setValidationMode] = useState('light')
  const [analysisAgentRef, setAnalysisAgentRef] = useNamespacedState('')
  const [patchAgentRef, setPatchAgentRef] = useNamespacedState('')
  const [gitSecretRef, setGitSecretRef] = useNamespacedState('')

  const handleSubmit = async (event: React.SubmitEvent) => {
    event.preventDefault()

    const trimmedRepoURL = repoURL.trim()
    const trimmedSchedule = schedule.trim()
    if (!isCredentialFreeGitHubRepositoryURL(trimmedRepoURL)) {
      toast.error('Repository URL must be a credential-free GitHub repository root, such as https://github.com/org/repo')
      return
    }
    if (trimmedSchedule && !isCronSchedule(trimmedSchedule)) {
      toast.error(everyScheduleError(trimmedSchedule) ?? 'Schedule must be a five-field cron expression with in-range values, such as 0 */6 * * *')
      return
    }
    if (!analysisAgentRef) {
      toast.error('Select an analysis agent before registering the repository')
      return
    }

    try {
      const body: Record<string, unknown> = {
        name,
        namespace,
        spec: {
          repoURL: trimmedRepoURL,
          branch,
          subPath: subPath || undefined,
          schedule: trimmedSchedule || undefined,
          historyDays: historyDays ? parseInt(historyDays, 10) : undefined,
          validationMode,
          analysisAgentRef: { name: analysisAgentRef },
          patchAgentRef: patchAgentRef ? { name: patchAgentRef } : undefined,
          gitSecretRef: gitSecretRef.trim() ? { name: gitSecretRef.trim() } : undefined,
        },
      }
      await createRepository.mutateAsync(body)
      toast.success('Repository registered')
      void navigate({ to: '/security' })
    } catch (error) {
      toast.error(`Failed to register repository: ${error instanceof Error ? error.message : 'Unknown error'}`)
    }
  }

  return (
    <Page>
      <div className="mx-auto flex w-full max-w-[720px] min-w-0 flex-col gap-8">
      <PageHeader
        breadcrumb={
          <>
            <Link to="/security" className="font-medium hover:text-foreground">Security</Link>
            <span aria-hidden="true">/</span>
            <span>New</span>
          </>
        }
        title="New security repository"
        description="Register a GitHub repository for threat modeling and code scanning."
      />

      <Card className="gap-0 p-5 min-[700px]:p-7">
          <form className="flex flex-col gap-7" onSubmit={handleSubmit}>
            <FormGroup label="Repository">
            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="security-repo-name" className="text-[13px] font-semibold">Name</label>
                <Input id="security-repo-name" value={name} onChange={(event) => setName(event.target.value)} placeholder="e.g. checkout-service" required />
              </div>
              <div className="space-y-2">
                <label htmlFor="security-repo-branch" className="text-[13px] font-semibold">Branch</label>
                <Input id="security-repo-branch" value={branch} onChange={(event) => setBranch(event.target.value)} placeholder="main" />
              </div>
            </div>

            <div className="space-y-2">
              <label htmlFor="security-repo-url" className="text-[13px] font-semibold">GitHub repository URL</label>
              <Input id="security-repo-url" value={repoURL} onChange={(event) => setRepoURL(event.target.value)} placeholder="https://github.com/owner/repo" required />
            </div>

            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="security-git-secret" className="text-[13px] font-semibold">Git Secret</label>
                <SecretNameField
                  id="security-git-secret"
                  value={gitSecretRef}
                  onChange={setGitSecretRef}
                  placeholder="Optional Git credential secret"
                />
              </div>
              <div className="space-y-2">
                <label htmlFor="security-sub-path" className="text-[13px] font-semibold">Sub-path</label>
                <Input id="security-sub-path" value={subPath} onChange={(event) => setSubPath(event.target.value)} placeholder="services/api" />
              </div>
            </div>
            </FormGroup>

            <FormGroup label="Agents">
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="security-analysis-agent" className="text-[13px] font-semibold">Analysis agent</label>
                <Select disabled={agentsLoading || noAgentsInNamespace} value={analysisAgentRef} onValueChange={setAnalysisAgentRef}>
                  <SelectTrigger id="security-analysis-agent" className="w-full max-w-full">
                    <span className="min-w-0 truncate"><SelectValue placeholder={agentsLoading ? 'Loading agents...' : 'Select analysis agent'} /></span>
                  </SelectTrigger>
                  <SelectContent>
                    {currentAgents.map((agent) => (
                      <SelectItem key={agent.metadata.name} value={agent.metadata.name}>{agent.metadata.name}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-2">
                <label htmlFor="security-patch-agent" className="text-[13px] font-semibold">Patch agent</label>
                <Select disabled={agentsLoading || noAgentsInNamespace} value={patchAgentRef} onValueChange={(value) => setPatchAgentRef(value === noPatchAgent ? '' : value)}>
                  <SelectTrigger id="security-patch-agent" className="w-full max-w-full">
                    <span className="min-w-0 truncate"><SelectValue placeholder="Optional patch agent" /></span>
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value={noPatchAgent}>Same as analysis agent</SelectItem>
                    {currentAgents.map((agent) => (
                      <SelectItem key={agent.metadata.name} value={agent.metadata.name}>{agent.metadata.name}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>

            <div className="space-y-2 rounded-md bg-well p-3">
              <p className="text-[13px] text-muted-foreground">
                Showing agents with a runtime from the <span className="font-medium text-foreground">{namespace}</span> namespace; scans run as agent Tasks.
              </p>
              {agentsProblem ? (
                <p role="alert" className="text-[13px] text-destructive">{loadProblemText('agents', agentsProblem)}</p>
              ) : noAgentsInNamespace ? (
                <div className="space-y-2 text-[13px] text-muted-foreground">
                  {namespaceAgentCount > 0 ? (
                    <p>
                      None of the {namespaceAgentCount} agent(s) in this namespace has a runtime. Give one a built-in runtime
                      (claude, codex, copilot, or opencode) or an external runtimeRef to use it here.
                    </p>
                  ) : (
                    <p>No agents are available in this namespace.</p>
                  )}
                  {systemAgentCount > 0 ? (
                    <div className="flex items-center gap-2">
                      <span>{systemAgentCount} agent(s) with a runtime are available in <span className="font-medium text-foreground">orka-system</span>.</span>
                      <Button type="button" variant="outline" size="sm" onClick={() => setNamespace('orka-system')}>
                        Switch to orka-system
                      </Button>
                    </div>
                  ) : (
                    <p>Create agents in this namespace or switch namespaces from the sidebar.</p>
                  )}
                </div>
              ) : null}
            </div>
            </FormGroup>

            <FormGroup label="Scanning">
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="security-validation-mode" className="text-[13px] font-semibold">Validation mode</label>
                <Select value={validationMode} onValueChange={setValidationMode}>
                  <SelectTrigger id="security-validation-mode"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="off">Off</SelectItem>
                    <SelectItem value="light">Light</SelectItem>
                    <SelectItem value="full">Full</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </div>

            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-2">
                <label htmlFor="security-schedule" className="text-[13px] font-semibold">Schedule</label>
                <Input id="security-schedule" value={schedule} onChange={(event) => setSchedule(event.target.value)} placeholder="0 */6 * * *" />
              </div>
              <div className="space-y-2">
                <label htmlFor="security-history-days" className="text-[13px] font-semibold">History Window (days)</label>
                <Input id="security-history-days" value={historyDays} onChange={(event) => setHistoryDays(event.target.value)} type="number" min={1} />
              </div>
            </div>

            </FormGroup>

            <div className="flex flex-wrap justify-end gap-2">
              <Button type="button" variant="outline" onClick={() => navigate({ to: '/security' })}>Cancel</Button>
              <Button type="submit" disabled={createRepository.isPending || noAgentsInNamespace}>Register repository</Button>
            </div>
          </form>
      </Card>
      </div>
    </Page>
  )
}
