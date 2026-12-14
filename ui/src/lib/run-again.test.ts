import { describe, expect, it } from 'vitest'
import type { Task } from '@/schemas/task'
import {
  RUN_AGAIN_MAX_NAME_LENGTH,
  RUN_AGAIN_SOURCE_ANNOTATION,
  RUN_AGAIN_SOURCE_UID_ANNOTATION,
  baseTaskName,
  buildRunAgainRequest,
  canRunAgain,
  runAgainName,
} from './run-again'

function task(spec: Task['spec'], metadata: Partial<Task['metadata']> = {}): Task {
  return {
    metadata: { name: 'nightly-build', namespace: 'team-a', uid: 'uid-1', ...metadata },
    spec,
    status: { phase: 'Failed' },
  }
}

describe('runAgainName', () => {
  it('appends a lowercase suffix', () => {
    expect(runAgainName('nightly-build', 'ab12c')).toBe('nightly-build-again-ab12c')
  })

  it('replaces a previous run-again suffix', () => {
    expect(runAgainName('nightly-build-again-zz9yx', 'ab12c')).toBe('nightly-build-again-ab12c')
    expect(baseTaskName('nightly-build-again-zz9yx')).toBe('nightly-build')
  })

  it('keeps a name that is only a suffix', () => {
    expect(baseTaskName('-again-zz9yx')).toBe('-again-zz9yx')
  })

  it('truncates long names to the limit without a trailing separator', () => {
    const name = runAgainName(`${'a'.repeat(50)}-${'b'.repeat(40)}`, 'ab12c')
    expect(name.length).toBeLessThanOrEqual(RUN_AGAIN_MAX_NAME_LENGTH)
    expect(name).toMatch(/^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/)
    expect(name.endsWith('-again-ab12c')).toBe(true)
    const dotted = runAgainName(`${'a'.repeat(50)}.${'b'.repeat(40)}`, 'ab12c')
    expect(dotted).not.toContain('.-')
  })

  it('generates a random lowercase suffix by default', () => {
    const names = new Set(Array.from({ length: 20 }, () => runAgainName('x')))
    expect(names.size).toBeGreaterThan(1)
    for (const name of names) expect(name).toMatch(/^x-again-[a-z0-9]{5}$/)
  })
})

describe('buildRunAgainRequest', () => {
  it('copies an agent task', () => {
    const request = buildRunAgainRequest(
      task({
        type: 'agent',
        agentRef: { name: 'coder', namespace: 'other' },
        prompt: 'Fix the bug',
        priority: 5,
        timeout: '30m',
        workspace: { intent: 'write', gitRepo: 'https://example.com/r.git', pushBranch: 'fix', forgeCredentialRef: { name: 'forge', key: 'token' }, createPR: true },
        agentRuntime: { allowedTools: ['Read', 'Edit'], maxTurns: 9 },
      }),
      { suffix: 'ab12c' },
    )
    expect(request).toEqual({
      name: 'nightly-build-again-ab12c',
      namespace: 'team-a',
      type: 'agent',
      annotations: { [RUN_AGAIN_SOURCE_ANNOTATION]: 'nightly-build', [RUN_AGAIN_SOURCE_UID_ANNOTATION]: 'uid-1' },
      agentRef: { name: 'coder' },
      prompt: 'Fix the bug',
      priority: 5,
      timeout: '30m',
      workspace: { intent: 'write', gitRepo: 'https://example.com/r.git', pushBranch: 'fix', forgeCredentialRef: { name: 'forge', key: 'token' }, createPR: true },
      agentRuntime: { allowedTools: ['Read', 'Edit'] },
    })
  })

  it('copies a container task, keeping priority zero', () => {
    const request = buildRunAgainRequest(
      task({ type: 'container', image: 'busybox', command: ['sh', '-c', 'exit 1'], priority: 0 }),
      { suffix: 'ab12c' },
    )
    expect(request).toMatchObject({ type: 'container', image: 'busybox', command: ['sh', '-c', 'exit 1'], priority: 0 })
  })

  it('copies an ai task with an agent', () => {
    const request = buildRunAgainRequest(
      task({ type: 'ai', agentRef: { name: 'writer' }, ai: { provider: 'p', model: 'm', prompt: 'hi', systemPrompt: 'sys' } }),
      { suffix: 'ab12c' },
    )
    expect(request.agentRef).toEqual({ name: 'writer' })
    expect(request.ai).toEqual({ provider: 'p', model: 'm', prompt: 'hi' })
  })

  it('omits empty optional fields', () => {
    const request = buildRunAgainRequest(task({ type: 'container', image: 'busybox', command: [] }), { suffix: 'ab12c' })
    expect(Object.keys(request).sort()).toEqual(['annotations', 'image', 'name', 'namespace', 'type'])
  })

  it('falls back to the supplied namespace', () => {
    const request = buildRunAgainRequest(task({ type: 'container', image: 'x' }, { namespace: undefined }), { namespace: 'ns-b', suffix: 'ab12c' })
    expect(request.namespace).toBe('ns-b')
  })

  it('never copies identity, status, session, secret, or unsupported fields', () => {
    const source = task(
      {
        type: 'agent',
        agentRef: { name: 'coder' },
        prompt: 'go',
        sessionRef: { name: 'old-conversation', append: true },
        secretRef: { name: 'tok' },
        env: [{ name: 'API_KEY', value: 'secret' }],
        webhookURL: 'https://hooks.example',
        retryPolicy: { maxRetries: 3 },
        schedule: '* * * * *',
        suspend: true,
        args: ['--x'],
        resources: { limits: { cpu: '1' } },
      },
      {
        resourceVersion: 'rv',
        ownerReferences: [{ kind: 'Task', name: 'parent' }],
        labels: { 'orka.ai/fork-of': 'x', team: 'a' },
        annotations: { 'orka.ai/fork-source': 'x', 'orka.ai/requested-by': 'u' },
      } as Partial<Task['metadata']>,
    )
    const request = buildRunAgainRequest(source, { suffix: 'ab12c' })
    for (const key of ['status', 'metadata', 'spec', 'uid', 'resourceVersion', 'ownerReferences', 'labels', 'sessionRef', 'secretRef', 'env', 'args', 'webhookURL', 'retryPolicy', 'schedule', 'suspend', 'resources', 'priorTaskRef', 'requestedBy', 'transaction']) {
      expect(request).not.toHaveProperty(key)
    }
    expect(request.annotations).toEqual({ [RUN_AGAIN_SOURCE_ANNOTATION]: 'nightly-build', [RUN_AGAIN_SOURCE_UID_ANNOTATION]: 'uid-1' })
    expect(JSON.stringify(request)).not.toContain('secret')
    expect(JSON.stringify(request)).not.toContain('old-conversation')
  })

  it('does not share nested objects with the source task', () => {
    const source = task({ type: 'agent', agentRef: { name: 'c' }, workspace: { intent: 'read', gitRepo: 'r' } })
    const request = buildRunAgainRequest(source, { suffix: 'ab12c' })
    ;(request.workspace as { gitRepo: string }).gitRepo = 'changed'
    expect(source.spec.workspace?.gitRepo).toBe('r')
  })

  it('does not chain suffixes across repeated runs', () => {
    const first = buildRunAgainRequest(task({ type: 'container', image: 'x' }), { suffix: 'aaaaa' })
    const second = buildRunAgainRequest(task({ type: 'container', image: 'x' }, { name: first.name }), { suffix: 'bbbbb' })
    expect(second.name).toBe('nightly-build-again-bbbbb')
    expect(second.annotations[RUN_AGAIN_SOURCE_ANNOTATION]).toBe(first.name)
  })
})

function apiShaped(spec: Record<string, unknown>): Task {
  return task({
    failedRunsHistoryLimit: 1,
    successfulRunsHistoryLimit: 3,
    startingDeadlineSeconds: 100,
    concurrencyPolicy: 'Forbid',
    requestedBy: { subject: 'user-1', email: 'rob@example.com', issuer: 'https://issuer' },
    ...spec,
  } as unknown as Task['spec'])
}

describe('API-shaped tasks', () => {
  const stored = {
    type: 'agent',
    agentRef: { name: 'coder' },
    prompt: 'Fix it',
    transaction: { audience: ['orka'], subject: 'u' },
  }

  it('offers Run again for a stored task with CRD defaults and server-set identity', () => {
    expect(canRunAgain(apiShaped(stored))).toBe(true)
    expect(canRunAgain(apiShaped({ type: 'container', image: 'busybox', command: ['false'] }))).toBe(true)
    expect(canRunAgain(apiShaped({ type: 'ai', ai: { provider: 'p', prompt: 'hi' } }))).toBe(true)
  })

  it('omits server-set and defaulted fields from the copy', () => {
    const request = buildRunAgainRequest(apiShaped(stored), { suffix: 'ab12c' })
    for (const key of ['requestedBy', 'transaction', 'failedRunsHistoryLimit', 'successfulRunsHistoryLimit', 'startingDeadlineSeconds', 'concurrencyPolicy']) {
      expect(request).not.toHaveProperty(key)
    }
    expect(request).toMatchObject({ type: 'agent', agentRef: { name: 'coder' }, prompt: 'Fix it' })
  })

  it.each([
    ['failedRunsHistoryLimit', 5],
    ['successfulRunsHistoryLimit', 0],
    ['startingDeadlineSeconds', 30],
    ['concurrencyPolicy', 'Allow'],
  ])('refuses a non-default %s', (key, value) => {
    expect(canRunAgain(apiShaped({ ...stored, [key]: value }))).toBe(false)
  })
})

describe('workspace copying', () => {
  const formWorkspace = {
    intent: 'write',
    gitRepo: 'https://example.com/r.git',
    sourceRepository: { provider: 'github', id: '1' },
    branch: 'main',
    ref: 'v1',
    subPath: 'pkg',
    readCredentialRef: { name: 'read', key: 'token' },
    publicationGitRepo: 'https://example.com/p.git',
    publicationRepository: { provider: 'github', id: '2' },
    publicationReadCredentialRef: { name: 'pread' },
    publicationCredentialRef: { name: 'pub', key: 'token' },
    forgeCredentialRef: { name: 'forge' },
    pushBranch: 'fix',
    prBaseBranch: 'main',
    createPR: true,
  }

  it('copies every workspace field the form can express', () => {
    const source = task({ type: 'agent', agentRef: { name: 'a' }, prompt: 'x', workspace: formWorkspace })
    expect(canRunAgain(source)).toBe(true)
    expect(buildRunAgainRequest(source, { suffix: 'ab12c' }).workspace).toEqual(formWorkspace)
  })

  it.each([
    'commitSigningCredentialRef',
    'expectedRemoteSHA',
    'prTitle',
    'prBody',
    'commitMessage',
    'allowedPaths',
    'maxChangedFiles',
  ])('refuses a workspace with %s', (key) => {
    const source = task({
      type: 'agent',
      agentRef: { name: 'a' },
      workspace: { intent: 'write', gitRepo: 'r', [key]: 'x' },
    } as unknown as Task['spec'])
    expect(canRunAgain(source)).toBe(false)
  })

  it.each(['readCredentialRef', 'forgeCredentialRef', 'publicationCredentialRef', 'sourceRepository'])(
    'refuses unknown keys inside %s',
    (key) => {
      const source = task({
        type: 'agent',
        agentRef: { name: 'a' },
        workspace: { intent: 'read', [key]: { name: 'n', provider: 'p', id: '1', extra: true } },
      } as unknown as Task['spec'])
      expect(canRunAgain(source)).toBe(false)
    },
  )

  it('never copies an unsupported workspace field even if the check is bypassed', () => {
    const source = task({
      type: 'agent',
      agentRef: { name: 'a' },
      workspace: { intent: 'write', gitRepo: 'r', commitSigningCredentialRef: { name: 's' } },
    } as unknown as Task['spec'])
    expect(JSON.stringify(buildRunAgainRequest(source, { suffix: 'ab12c' }))).not.toContain('commitSigningCredentialRef')
  })
})

describe('canRunAgain', () => {
  it('accepts form-shaped specs of every type', () => {
    expect(canRunAgain(task({ type: 'container', image: 'x', command: ['a'], priority: 1, timeout: '5m' }))).toBe(true)
    expect(canRunAgain(task({ type: 'ai', agentRef: { name: 'a' }, ai: { provider: 'p', model: 'm', prompt: 'hi' } }))).toBe(true)
    expect(canRunAgain(task({ type: 'ai', ai: { provider: 'p', prompt: 'hi' } }))).toBe(true)
    expect(canRunAgain(task({
      type: 'agent',
      agentRef: { name: 'a' },
      prompt: 'go',
      workspace: { intent: 'write', gitRepo: 'r', createPR: true, forgeCredentialRef: { name: 'f' } },
      agentRuntime: { allowedTools: ['Read'] },
    }))).toBe(true)
  })

  const cases: [string, Task['spec']][] = [
    ['container args', { type: 'container', image: 'x', args: ['--a'] }],
    ['container env', { type: 'container', image: 'x', env: [{ name: 'A', value: 'b' }] }],
    ['retryPolicy', { type: 'container', image: 'x', retryPolicy: { maxRetries: 2 } }],
    ['resources', { type: 'container', image: 'x', resources: {} }],
    ['ai systemPrompt', { type: 'ai', ai: { provider: 'p', systemPrompt: 's' } }],
    ['ai skills', { type: 'ai', ai: { provider: 'p', skills: [{ configMapRef: { name: 'c' } }] } }],
    ['ai tools', { type: 'ai', ai: { provider: 'p', tools: ['t'] } }],
    ['ai providerRef', { type: 'ai', ai: { providerRef: { name: 'p' } } }],
    ['agentRef namespace', { type: 'agent', agentRef: { name: 'a', namespace: 'o' }, prompt: 'x' }],
    ['agentRuntime maxTurns', { type: 'agent', agentRef: { name: 'a' }, agentRuntime: { maxTurns: 3 } }],
    ['agentRuntime disallowedTools', { type: 'agent', agentRef: { name: 'a' }, agentRuntime: { disallowedTools: ['x'] } }],
    ['agentRuntime allowBash', { type: 'agent', agentRef: { name: 'a' }, agentRuntime: { allowBash: true } }],
    ['sessionRef', { type: 'agent', agentRef: { name: 'a' }, sessionRef: { name: 's' } }],
    ['schedule', { type: 'container', image: 'x', schedule: '* * * * *' }],
    ['suspend', { type: 'container', image: 'x', suspend: true }],
    ['timeZone', { type: 'container', image: 'x', timeZone: 'UTC' }],
    ['concurrencyPolicy', { type: 'container', image: 'x', concurrencyPolicy: 'Allow' }],
    ['secretRef', { type: 'container', image: 'x', secretRef: { name: 's' } }],
    ['webhookURL', { type: 'container', image: 'x', webhookURL: 'https://h' }],
    ['a field of another type', { type: 'container', image: 'x', prompt: 'p' }],
    ['an unknown field', { type: 'container', image: 'x', futureField: 1 } as unknown as Task['spec']],
  ]
  it.each(cases)('rejects %s', (_label, spec) => {
    expect(canRunAgain(task(spec))).toBe(false)
  })

  it('rejects an unknown task type', () => {
    expect(canRunAgain(task({ type: 'mystery' } as unknown as Task['spec']))).toBe(false)
  })
})
