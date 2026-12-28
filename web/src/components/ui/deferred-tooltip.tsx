import { DeferredMenu } from './deferred-menu'
import { FlowTooltip, type FlowTooltipProps } from './tooltip'

export function DeferredTooltip({ children, ...props }: FlowTooltipProps) {
  return <DeferredMenu trigger={children}>{slot => <FlowTooltip {...props}>{slot}</FlowTooltip>}</DeferredMenu>
}
