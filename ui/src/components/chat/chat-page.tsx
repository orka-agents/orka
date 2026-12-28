import { useEffect, useRef, useState } from 'react'
import { ChatMessageList } from './chat-message-list'
import { ChatInput } from './chat-input'
import { ChatRecent } from './chat-recent'
import { ChatResume } from './chat-resume'
import { useSendMessage, useChatConfig } from '@/hooks/use-chat'
import { useProviderList } from '@/hooks/use-providers'
import { useDocumentTitle } from '@/hooks/use-document-title'
import { useChatStore } from '@/stores/chat'
import { useUIStore } from '@/stores/ui'
import { isForbiddenError } from '@/lib/api-client'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { PageHeader } from '@/components/layout/page-header'
import { Plus } from 'lucide-react'

const SERVER_DEFAULT = '__default__'

export function ChatPage({ resumeSessionId, onResumed }: { resumeSessionId?: string; onResumed?: () => void } = {}) {
  useDocumentTitle('Chat')
  const sendMessage = useSendMessage()
  const { data: config } = useChatConfig()
  const { data: providersData, error: providersError } = useProviderList()
  const namespace = useUIStore((s) => s.namespace)
  const composerRef = useRef<HTMLTextAreaElement>(null)
  const [cancelledResume, setCancelledResume] = useState<string | null>(null)
  if (!resumeSessionId && cancelledResume) setCancelledResume(null)
  const pendingResume = resumeSessionId && onResumed && resumeSessionId !== cancelledResume ? resumeSessionId : undefined
  const {
    currentSessionId,
    newSession,
    messages,
    provider,
    model,
    setProvider,
    setModel,
    selectNamespace,
    activeNamespace,
    isStreaming,
  } = useChatStore()
  useEffect(() => {
    selectNamespace(namespace)
  }, [namespace, selectNamespace])
  const providersForbidden = isForbiddenError(providersError)
  const providers = providersForbidden ? [] : (providersData?.items ?? [])
  const providerGone =
    activeNamespace === namespace &&
    provider !== '' &&
    (providersForbidden || (providersData !== undefined && !providers.some((p) => p.name === provider)))
  useEffect(() => {
    if (!providerGone) return
    setProvider('')
    setModel('')
  }, [providerGone, setProvider, setModel])
  const readyProviders = providers.filter((p) => p.ready !== false)
  const soleReadyProvider =
    activeNamespace === namespace &&
    provider === '' &&
    config !== undefined &&
    !config.provider &&
    readyProviders.length === 1 &&
    providers.length === 1
      ? readyProviders[0]
      : undefined
  useEffect(() => {
    if (!soleReadyProvider) return
    setProvider(soleReadyProvider.name)
    setModel(soleReadyProvider.defaultModel ?? '')
  }, [soleReadyProvider, setProvider, setModel])
  const hasServerDefault = Boolean(config?.provider)
  const noProviderSelected = !provider && config !== undefined && !hasServerDefault
  const resuming = Boolean(pendingResume)
  const providersErrorMessage = providersError
    ? providersForbidden
      ? hasServerDefault
        ? `Not authorized to list Providers in ${namespace}; only the server default is available.`
        : `Not authorized to list Providers in ${namespace}; an explicit Provider is required to send.`
      : `Providers unavailable: ${providersError instanceof Error ? providersError.message : 'unknown error'}`
    : undefined
  const serverDefaultLabel = config?.provider
    ? `Server default (${config.provider}${config.model ? ` / ${config.model}` : ''})`
    : 'Server default'
  const effectiveModel = model || (provider ? providers.find((p) => p.name === provider)?.defaultModel : config?.model)
  const modelNeedsProvider = !provider && !config?.provider

  const handleNewChat = () => {
    if (useChatStore.getState().isStreaming && !confirm('Stop the current reply and delete this chat?')) return
    if (pendingResume) {
      setCancelledResume(pendingResume)
      onResumed?.()
    }
    newSession()
    composerRef.current?.focus()
  }

  const handleProviderChange = (value: string) => {
    const next = value === SERVER_DEFAULT ? '' : value
    setProvider(next)
    setModel(next ? providers.find((p) => p.name === next)?.defaultModel ?? '' : '')
  }

  return (
    <div className="-m-4 flex h-[calc(100%+2rem)] flex-col md:-m-6 md:h-[calc(100%+3rem)]">
      {pendingResume && onResumed && (
        <ChatResume key={pendingResume} sessionId={pendingResume} onDone={onResumed} />
      )}
      <div className="border-b border-border bg-bar px-4 py-3 md:px-6">
        <PageHeader
          title="Chat"
          meta={(currentSessionId || effectiveModel) && (
            <>
              {currentSessionId && (
                <Badge variant="secondary" className="min-w-0 max-w-full justify-start font-mono text-[11px]" title={currentSessionId}>
                  <span className="truncate">{currentSessionId}</span>
                </Badge>
              )}
              {effectiveModel && (
                <Badge variant="outline" className="min-w-0 max-w-full justify-start font-mono text-[11px]" title={effectiveModel}>
                  <span className="truncate">{effectiveModel}</span>
                </Badge>
              )}
            </>
          )}
          action={messages.length > 0 && (
            <Button variant="ghost" size="sm" onClick={handleNewChat} className="h-7 shrink-0 text-xs">
              <Plus className="mr-1 h-3 w-3" /> New Chat
            </Button>
          )}
        />
        {(providersErrorMessage || modelNeedsProvider) && (
          <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-[11px]">
            {providersErrorMessage && (
              <p role="alert" className={providersForbidden ? 'text-muted-foreground' : 'text-destructive'}>
                {providersErrorMessage}
              </p>
            )}
            {modelNeedsProvider && (
              <p id="chat-model-hint" className="text-muted-foreground">
                Choose a provider to override the model.
              </p>
            )}
          </div>
        )}
      </div>

      <div className="flex min-h-0 flex-1 flex-col md:flex-row">
        <ChatRecent onNewChat={handleNewChat} />
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">
          <ChatMessageList />

          <ChatInput
            textareaRef={composerRef}
            onSend={sendMessage}
            disabled={noProviderSelected || resuming}
            disabledHint={resuming ? 'Opening chat…' : noProviderSelected ? 'Choose a provider before sending.' : undefined}
            controls={
              <>
                <Select value={provider || (hasServerDefault ? SERVER_DEFAULT : '')} onValueChange={handleProviderChange} disabled={isStreaming}>
                  <SelectTrigger className="h-8 min-w-0 flex-1 font-mono text-xs sm:w-auto sm:min-w-40 sm:flex-none" aria-label="Chat provider">
                    <span className="min-w-0 truncate"><SelectValue placeholder="Provider" /></span>
                  </SelectTrigger>
                  <SelectContent>
                    {hasServerDefault && <SelectItem value={SERVER_DEFAULT}>{serverDefaultLabel}</SelectItem>}
                    {providers.map((p) => (
                      <SelectItem key={p.name} value={p.name}>
                        {p.name}
                        {p.type && ` (${p.type})`}
                        {p.ready === false && ' — not ready'}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <Input
                  aria-label="Chat model"
                  aria-describedby={modelNeedsProvider ? 'chat-model-hint' : undefined}
                  value={model}
                  onChange={(e) => setModel(e.target.value)}
                  placeholder={provider ? providers.find((p) => p.name === provider)?.defaultModel || 'model' : config?.model || 'model (server default)'}
                  disabled={isStreaming || modelNeedsProvider}
                  className="h-8 min-w-0 flex-1 font-mono text-xs sm:w-48 sm:flex-none"
                />
              </>
            }
          />
        </div>
      </div>
    </div>
  )
}
