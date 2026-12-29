export const startingAgentStreams = new WeakMap<AbortSignal, () => void>()

export function stopAgentStream(controller: AbortController | undefined, stop: () => Promise<void>) {
  const detach = controller && startingAgentStreams.get(controller.signal)
  if (detach) detach()
  else { void stop(); controller?.abort() }
}
