import { FileText } from 'lucide-react'

interface TaskFilesChangedProps {
  files: string[]
}

export function TaskFilesChanged({ files }: TaskFilesChangedProps) {
  if (!files.length) {
    return <p className="text-sm text-muted-foreground">No files changed</p>
  }

  return (
    <ul className="divide-y divide-border rounded-lg border" data-testid="files-changed">
      {files.map((file) => (
        <li key={file} className="flex items-center gap-2.5 px-3 py-2 font-mono text-[13px] [overflow-wrap:anywhere]">
          <FileText className="size-4 shrink-0 text-muted-foreground" />
          {file}
        </li>
      ))}
    </ul>
  )
}
