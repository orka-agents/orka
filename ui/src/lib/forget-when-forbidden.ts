import type { QueryClient, QueryKey } from '@tanstack/react-query'
import { isForbiddenError } from './api-client'

export async function forgetWhenForbidden<T>(client: QueryClient, queryKey: QueryKey, load: () => Promise<T>): Promise<T> {
  const query = client.getQueryCache().find({ queryKey, exact: true })
  try {
    return await load()
  } catch (error) {
    if (isForbiddenError(error)) query?.setState({ data: undefined })
    throw error
  }
}
