import { Skeleton } from '@/components/ui/skeleton'
import { ListAccessError } from '@/components/ui/list-access-error'
import { SectionHeader } from '@/components/ui/section-header'
import { useFindings } from '@/hooks/use-security'
import { isForbiddenError } from '@/lib/api-client'
import { FindingTable } from './finding-table'

export function RecommendedFindings({ repositoryName }: { repositoryName: string }) {
  const { data, isLoading, error } = useFindings(repositoryName, { recommended: 'true', limit: '5' })

  return (
    <section className="flex min-w-0 flex-col gap-3.5">
      <SectionHeader title="Recommended Findings" />
      {error && (isForbiddenError(error) || !data) ? (
        <ListAccessError error={error} resource="recommended findings" />
      ) : isLoading ? (
        <Skeleton className="h-32 w-full" />
      ) : (
        <FindingTable findings={data?.items ?? []} />
      )}
    </section>
  )
}
