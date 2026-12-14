export type TaskTypeParam = 'ai' | 'agent' | 'container'

export function parseTaskTypeParam(value: unknown): TaskTypeParam | undefined {
  return value === 'ai' || value === 'agent' || value === 'container' ? value : undefined
}
