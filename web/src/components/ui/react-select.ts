import { Trigger as Primitive } from '@radix-ui/react-select'
import { withTriggerClick } from './trigger-click'
export * from '@radix-ui/react-select'
export const Trigger = withTriggerClick(Primitive, true)
export { Trigger as SelectTrigger }
