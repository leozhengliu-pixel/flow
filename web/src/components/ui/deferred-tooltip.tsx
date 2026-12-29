import type { ComponentProps } from 'react'
import { DeferredMenu } from './deferred-menu'
import { FlowTooltip, type FlowTooltipProps } from './tooltip'

export type DeferredTooltipTrigger = ComponentProps<typeof DeferredMenu>['trigger']
type Props = Omit<FlowTooltipProps, 'children'> & { children: DeferredTooltipTrigger }

export function DeferredTooltip({ children, ...props }: Props) {
  return <DeferredMenu hintOnly trigger={children}>{slot => <FlowTooltip {...props}>{slot}</FlowTooltip>}</DeferredMenu>
}
