import { http, HttpResponse } from 'msw'
import { queryTaskList } from '@/demo/task-list-query'
import type { Task } from '@/schemas/task'

export type TaskListRequestLog = URLSearchParams[]

export function serveTasks(tasks: Task[] | (() => Task[]), requests?: TaskListRequestLog) {
  return http.get('/api/v1/tasks', ({ request }) => {
    const params = new URL(request.url).searchParams
    requests?.push(params)
    const result = queryTaskList(typeof tasks === 'function' ? tasks() : tasks, params)
    return result.status === 200
      ? HttpResponse.json(result.body)
      : HttpResponse.json({ error: { code: result.status, message: result.message } }, { status: result.status })
  })
}
