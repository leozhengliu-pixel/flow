import { Trigger as Primitive } from '@radix-ui/react-dropdown-menu'
import { withTriggerClick } from './trigger-click'
export * from '@radix-ui/react-dropdown-menu'
export const Trigger = withTriggerClick(Primitive)
export { Trigger as DropdownMenuTrigger }
