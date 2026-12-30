import { Link } from '@tanstack/react-router'
import { ArrowLeft } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { SectionHeader } from '@/components/ui/section-header'
import { DefinitionList } from '@/components/ui/definition-list'
import { Badge } from '@/components/ui/badge'
import { Skeleton } from '@/components/ui/skeleton'
import { ListAccessError } from '@/components/ui/list-access-error'
import { Page } from '@/components/layout/page'
import { PageHeader } from '@/components/layout/page-header'
import { AccessErrorView, NotFoundView } from '@/components/common/not-found-page'
import {
  useCreatePullRequest,
  useDismissFinding,
  useFinding,
  useGeneratePatch,
  usePatchProposals,
  useReopenFinding,
  useValidateFinding,
} from '@/hooks/use-security'
import { isForbiddenError, isNotFoundError } from '@/lib/api-client'
import { downloadTaskArtifact } from '@/hooks/use-task-artifacts'
import { useUIStore } from '@/stores/ui'
import type { SecurityFinding } from '@/schemas/security'
import { cn } from '@/lib/utils'
import { PatchProposalCard } from './patch-proposal-card'
import { SeverityMarker } from './finding-count-badges'

export function FindingDetail({ findingId }: { findingId: string }) {
  const namespace = useUIStore((s) => s.namespace)
  const { data: finding, isLoading, error } = useFinding(findingId)

  if (isLoading) {
    return <Skeleton className="h-96 w-full" />
  }

  const backToSecurity = (
    <Button asChild variant="outline">
      <Link to="/security"><ArrowLeft className="mr-1 h-4 w-4" />Back to Security</Link>
    </Button>
  )

  if (isForbiddenError(error) || (error && !isNotFoundError(error) && !finding)) {
    return <AccessErrorView title="Could not load finding" resource={`finding ${findingId}`} error={error} action={backToSecurity} />
  }

  if (isNotFoundError(error) || !finding) {
    return (
      <NotFoundView
        title="Finding not found"
        headline={`No finding with ID "${findingId}" in ${namespace}`}
        hint="It may belong to another namespace, or its repository may have been removed."
        action={backToSecurity}
      />
    )
  }

  return <FindingDetailContent findingId={findingId} finding={finding} />
}

function FindingDetailContent({ findingId, finding }: { findingId: string; finding: SecurityFinding }) {
  const namespace = useUIStore((s) => s.namespace)
  const patches = usePatchProposals(findingId)
  const generatePatch = useGeneratePatch(findingId)
  const validateFinding = useValidateFinding(findingId)
  const createPullRequest = useCreatePullRequest(findingId)
  const dismissFinding = useDismissFinding(findingId)
  const reopenFinding = useReopenFinding(findingId)

  const latestSuccessfulPatch = (patches.data?.items ?? []).find((proposal) => proposal.status === 'succeeded' || proposal.status === 'pr_opened')
  let parsedValidation: Record<string, unknown> | null = null
  if (finding.validationJSON) {
    try {
      parsedValidation = JSON.parse(finding.validationJSON) as Record<string, unknown>
    } catch {
      parsedValidation = null
    }
  }
  type Evidence = NonNullable<SecurityFinding['evidence']>[number]
  const validationArtifactRefs = (finding.evidence ?? []).filter((evidence): evidence is Evidence & { taskName: string; name: string } =>
    evidence.kind === 'artifact' &&
    !!evidence.taskName &&
    (evidence.name === 'security-validation.json' || evidence.name === 'security-validation.txt'),
  )

  const remediation = [
    { title: 'Root cause', text: finding.rootCause },
    { title: 'Guidance', text: finding.remediation },
    { title: 'Suggested action', text: finding.suggestedAction },
    { title: 'Reproduction', text: finding.reproduction },
    { title: 'Suggested regression test', text: finding.suggestedRegressionTest },
    { title: 'Why existing tests miss this', text: finding.whyTestsDoNotAlreadyCoverThis },
    { title: 'Minimum fix scope', text: finding.minimumFixScope },
  ].filter((entry) => entry.text)

  const contextItems = [
    { term: 'Repository', value: finding.repositoryScan, mono: true },
    ...(finding.sliceID ? [{ term: 'Slice', value: finding.sliceID, mono: true }] : []),
    ...(finding.category ? [{ term: 'Category', value: finding.category }] : []),
    ...(finding.triage ? [{ term: 'Triage', value: finding.triage }] : []),
    { term: 'Confidence', value: finding.confidence },
    { term: 'Commit', value: finding.commitSHA || '-', mono: true },
    { term: 'Location', value: finding.filePath ? `${finding.filePath}${finding.line ? `:${finding.line}` : ''}` : '-', mono: true },
    ...(finding.scanTaskName ? [{ term: 'Scan task', value: finding.scanTaskName, mono: true }] : []),
    { term: 'Validation', value: finding.validationStatus },
    ...(finding.prURL ? [{
      term: 'Pull request',
      value: (
        <a href={finding.prURL} target="_blank" rel="noreferrer" className="text-primary hover:underline">
          Open PR #{finding.prNumber}
        </a>
      ),
    }] : []),
  ]

  const evidence = finding.evidence ?? []
  const patchItems = patches.data?.items ?? []

  return (
    <Page>
      <PageHeader
        title={finding.title}
        description={finding.summary}
        breadcrumb={
          <div className="flex min-w-0 flex-col gap-2.5">
            <div className="flex flex-wrap items-center gap-2">
              <Link to="/security" className="font-medium hover:text-foreground">Security</Link>
              <span aria-hidden="true">/</span>
              <Link to="/security/$repoId" params={{ repoId: finding.repositoryScan }} className="font-medium [overflow-wrap:anywhere] hover:text-foreground">
                {finding.repositoryScan}
              </Link>
            </div>
            <div className="flex flex-wrap items-center gap-3">
              <SeverityMarker severity={finding.severity} />
              <Badge variant="outline">{finding.validationStatus}</Badge>
              <Badge variant="outline">{finding.state}</Badge>
            </div>
          </div>
        }
        action={
          <>
            {finding.state === 'dismissed' ? (
              <Button
                variant="outline"
                onClick={async () => {
                  try {
                    await reopenFinding.mutateAsync()
                    toast.success('Finding reopened')
                  } catch (error) {
                    toast.error(`Failed to reopen finding: ${error instanceof Error ? error.message : 'Unknown error'}`)
                  }
                }}
              >
                Reopen
              </Button>
            ) : (
              <Button
                variant="outline"
                onClick={async () => {
                  try {
                    await dismissFinding.mutateAsync()
                    toast.success('Finding dismissed')
                  } catch (error) {
                    toast.error(`Failed to dismiss finding: ${error instanceof Error ? error.message : 'Unknown error'}`)
                  }
                }}
              >
                Dismiss
              </Button>
            )}
            <Button
              variant="outline"
              onClick={async () => {
                try {
                  await validateFinding.mutateAsync()
                  toast.success('Validation task started')
                } catch (error) {
                  toast.error(`Failed to start validation: ${error instanceof Error ? error.message : 'Unknown error'}`)
                }
              }}
              disabled={validateFinding.isPending || finding.validationStatus === 'pending'}
            >
              {finding.validationStatus === 'pending' ? 'Validation running' : 'Validate / Reproduce'}
            </Button>
            <Button
              onClick={async () => {
                try {
                  await generatePatch.mutateAsync()
                  toast.success('Patch generation started')
                } catch (error) {
                  toast.error(`Failed to generate patch: ${error instanceof Error ? error.message : 'Unknown error'}`)
                }
              }}
              disabled={generatePatch.isPending}
            >
              Generate patch
            </Button>
            <Button
              variant="secondary"
              onClick={async () => {
                try {
                  const result = await createPullRequest.mutateAsync()
                  toast.success(`Pull request created${result.prNumber ? ` (#${result.prNumber})` : ''}`)
                } catch (error) {
                  toast.error(`Failed to open pull request: ${error instanceof Error ? error.message : 'Unknown error'}`)
                }
              }}
              disabled={!latestSuccessfulPatch || createPullRequest.isPending}
            >
              Open PR
            </Button>
          </>
        }
      />

      <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
        <Panel title="Remediation">
          {remediation.length === 0 ? (
            <p className="text-sm text-muted-foreground">-</p>
          ) : (
            <div className="flex flex-col gap-4 text-sm">
              {remediation.map((entry) => (
                <div key={entry.title}>
                  <div className="label-mono text-muted-foreground">{entry.title}</div>
                  <p className="mt-1 [overflow-wrap:anywhere]">{entry.text}</p>
                </div>
              ))}
            </div>
          )}
        </Panel>

        <Panel title="Context">
          <DefinitionList items={contextItems} />
        </Panel>
      </div>

      <Panel title="Evidence" wide>
        {evidence.length === 0 ? (
          <div className="text-sm text-muted-foreground">No evidence artifacts referenced.</div>
        ) : (
          <div className="flex flex-col gap-3">
            {evidence.map((item, index) => (
              <div key={`${item.name || item.label || 'evidence'}-${index}`} className="flex flex-col gap-2 text-sm">
                {item.kind === 'artifact' && item.taskName && item.name ? (
                  <ArtifactDownloadLink
                    taskName={item.taskName}
                    filename={item.name}
                    namespace={namespace}
                    className="font-mono text-[13px] font-medium"
                  >
                    {item.label || item.name || 'Evidence'}
                  </ArtifactDownloadLink>
                ) : (
                  <div className="font-mono text-[13px] font-medium [overflow-wrap:anywhere]">
                    {item.path
                      ? `${item.path}${item.startLine ? `:${item.startLine}${item.endLine && item.endLine !== item.startLine ? `-${item.endLine}` : ''}` : ''}`
                      : item.label || item.name || 'Evidence'}
                  </div>
                )}
                <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-muted-foreground">
                  <span>{item.kind}</span>
                  {item.role && <Badge variant="outline">{item.role.replace('_', ' ')}</Badge>}
                  {item.symbol && <span className="text-xs">Symbol: {item.symbol}</span>}
                  {item.taskName && <span className="text-xs">Task: {item.taskName}</span>}
                </div>
                {item.quote && <pre tabIndex={0} role="region" aria-label={`Quote from ${item.path || item.label || item.name || 'evidence'}`} className={codeClassName}>{item.quote}</pre>}
              </div>
            ))}
          </div>
        )}
      </Panel>

      <div className="flex flex-wrap items-start gap-x-12 gap-y-9">
        {finding.validationJSON && (
          <Panel title="Validation">
            <div className="flex flex-col gap-4 text-sm">
              {parsedValidation && typeof parsedValidation.summary === 'string' && (
                <div>
                  <div className="label-mono text-muted-foreground">Summary</div>
                  <p className="mt-1">{parsedValidation.summary}</p>
                </div>
              )}

              {parsedValidation && Array.isArray(parsedValidation.validation_steps) && parsedValidation.validation_steps.length > 0 && (
                <div>
                  <div className="label-mono text-muted-foreground">Validation steps</div>
                  <div className="mt-1 flex flex-col gap-2">
                    {parsedValidation.validation_steps.map((step, index) => (
                      <div key={`${String(step)}-${index}`}>{String(step)}</div>
                    ))}
                  </div>
                </div>
              )}

              {parsedValidation && typeof parsedValidation.attack_path_analysis === 'string' && (
                <div>
                  <div className="label-mono text-muted-foreground">Attack-path analysis</div>
                  <p className="mt-1 whitespace-pre-wrap">{parsedValidation.attack_path_analysis}</p>
                </div>
              )}

              {([
                ['Assumptions', parsedValidation?.assumptions],
                ['Controls', parsedValidation?.controls],
                ['Blindspots', parsedValidation?.blindspots],
              ] as const).map(([title, items]) => Array.isArray(items) && (
                <div key={title}>
                  <div className="label-mono text-muted-foreground">{title}</div>
                  <div className="mt-1 flex flex-col gap-2">
                    {items.map((item, index) => (
                      <div key={`${String(item)}-${index}`}>{String(item)}</div>
                    ))}
                  </div>
                </div>
              ))}

              {validationArtifactRefs.length > 0 && (
                <div>
                  <div className="label-mono text-muted-foreground">Validation Artifacts</div>
                  <div className="mt-1 flex flex-col gap-2">
                    {validationArtifactRefs.map((item, index) => (
                      <ArtifactDownloadLink
                        key={`${item.taskName || 'task'}-${item.name || index}`}
                        taskName={item.taskName}
                        filename={item.name}
                        namespace={namespace}
                        className="block"
                      >
                        {item.label || item.name}
                      </ArtifactDownloadLink>
                    ))}
                  </div>
                </div>
              )}

              {!parsedValidation && (
                <pre tabIndex={0} role="region" aria-label="Validation output" className={codeClassName}>{finding.validationJSON}</pre>
              )}
            </div>
          </Panel>
        )}

        <Panel title="Patch proposals" count={patchItems.length > 0 ? patchItems.length : undefined}>
          {patches.error && (isForbiddenError(patches.error) || patchItems.length === 0) ? (
            <ListAccessError error={patches.error} resource="patch proposals" />
          ) : patches.isLoading ? (
            <Skeleton className="h-24 w-full" />
          ) : patchItems.length === 0 ? (
            <div className="text-sm text-muted-foreground">No patch proposals yet.</div>
          ) : (
            <div className="flex flex-col gap-3">
              {patchItems.map((proposal) => (
                <PatchProposalCard key={proposal.id} proposal={proposal} />
              ))}
            </div>
          )}
        </Panel>
      </div>
    </Page>
  )
}

function Panel({ title, count, wide = false, children }: {
  title: string
  count?: number
  wide?: boolean
  children: React.ReactNode
}) {
  return (
    <section className={cn('flex flex-col gap-3.5', wide ? 'min-w-0 basis-full' : 'min-w-[min(100%,260px)] flex-1')}>
      <SectionHeader title={title} count={count} />
      {children}
    </section>
  )
}

const codeClassName = 'max-h-96 overflow-auto rounded-lg bg-code p-5 font-mono text-[13px] leading-[1.65] text-code-foreground whitespace-pre-wrap [overflow-wrap:anywhere]'

function ArtifactDownloadLink({ taskName, filename, namespace, className, children }: {
  taskName: string
  filename: string
  namespace: string
  className?: string
  children: React.ReactNode
}) {
  return (
    <button
      type="button"
      className={`text-left text-primary hover:underline ${className ?? ''}`}
      onClick={() => {
        downloadTaskArtifact(taskName, filename, namespace).catch((error: unknown) => {
          toast.error(`Failed to download ${filename}: ${error instanceof Error ? error.message : 'Unknown error'}`)
        })
      }}
    >
      {children}
    </button>
  )
}
