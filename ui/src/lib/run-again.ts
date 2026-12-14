import type { Task } from '@/schemas/task'

export const RUN_AGAIN_SOURCE_ANNOTATION = 'ai.orka.dashboard/run-again-of'
export const RUN_AGAIN_SUFFIX_LENGTH = 5
export const RUN_AGAIN_MAX_NAME_LENGTH = 63

const nameSuffixPattern = /-again-[a-z0-9]{5}$/
const suffixAlphabet = 'abcdefghijklmnopqrstuvwxyz0123456789'

export interface RunAgainRequest extends Record<string, unknown> {
  name: string
  namespace: string
  type: Task['spec']['type']
  annotations: Record<string, string>
}

const commonKeys = ['type', 'priority', 'timeout']
const allowedSpecKeys: Record<string, readonly string[]> = {
  container: [...commonKeys, 'image', 'command'],
  ai: [...commonKeys, 'agentRef', 'ai'],
  agent: [...commonKeys, 'agentRef', 'prompt', 'workspace', 'agentRuntime'],
}
const allowedNestedKeys: Record<string, readonly string[]> = {
  agentRef: ['name'],
  ai: ['provider', 'model', 'prompt'],
  agentRuntime: ['allowedTools'],
}

function onlyKeys(value: unknown, allowed: readonly string[]): boolean {
  if (value === null || typeof value !== 'object') return true
  return Object.entries(value).every(([key, entry]) => entry === undefined || allowed.includes(key))
}

export function canRunAgain(task: Task): boolean {
  const spec = task.spec as Record<string, unknown> | undefined
  if (!spec) return false
  const allowed = allowedSpecKeys[String(spec.type)]
  if (!allowed || !onlyKeys(spec, allowed)) return false
  return Object.entries(allowedNestedKeys).every(([key, nested]) => onlyKeys(spec[key], nested))
}

function randomSuffix(): string {
  const bytes = new Uint8Array(RUN_AGAIN_SUFFIX_LENGTH)
  globalThis.crypto.getRandomValues(bytes)
  return Array.from(bytes, (byte) => suffixAlphabet[byte % suffixAlphabet.length]).join('')
}

export function baseTaskName(name: string): string {
  const stripped = name.replace(nameSuffixPattern, '')
  return stripped || name
}

export function runAgainName(sourceName: string, suffix: string = randomSuffix()): string {
  const tail = `-again-${suffix}`
  const base = baseTaskName(sourceName)
    .slice(0, RUN_AGAIN_MAX_NAME_LENGTH - tail.length)
    .replace(/[-.]+$/, '')
  return `${base}${tail}`
}

function cloneDefined<T>(value: T): T {
  return structuredClone(value)
}

export function buildRunAgainRequest(
  task: Task,
  options: { namespace?: string; suffix?: string } = {},
): RunAgainRequest {
  const { spec, metadata } = task
  const request: RunAgainRequest = {
    name: runAgainName(metadata.name, options.suffix),
    namespace: metadata.namespace ?? options.namespace ?? 'default',
    type: spec.type,
    annotations: { [RUN_AGAIN_SOURCE_ANNOTATION]: metadata.name },
  }

  if (spec.type === 'container') {
    if (spec.image) request.image = spec.image
    if (spec.command && spec.command.length > 0) request.command = [...spec.command]
  } else if (spec.type === 'ai') {
    if (spec.agentRef?.name) request.agentRef = { name: spec.agentRef.name }
    if (spec.ai) {
      const ai: Record<string, unknown> = {}
      if (spec.ai.provider) ai.provider = spec.ai.provider
      if (spec.ai.model) ai.model = spec.ai.model
      if (spec.ai.prompt !== undefined) ai.prompt = spec.ai.prompt
      request.ai = ai
    }
  } else if (spec.type === 'agent') {
    if (spec.agentRef?.name) request.agentRef = { name: spec.agentRef.name }
    if (spec.prompt !== undefined) request.prompt = spec.prompt
    if (spec.workspace) request.workspace = cloneDefined(spec.workspace)
    if (spec.agentRuntime?.allowedTools) {
      request.agentRuntime = { allowedTools: [...spec.agentRuntime.allowedTools] }
    }
  }

  if (spec.priority !== undefined) request.priority = spec.priority
  if (spec.timeout) request.timeout = spec.timeout
  return request
}
