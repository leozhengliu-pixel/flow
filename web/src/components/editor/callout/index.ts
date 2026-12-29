import { ReactNodeViewRenderer } from '@tiptap/react'
import { DescriptionCalloutSchema } from '@/components/issue/editor/callout-extension'
import { CalloutView } from './callout-node-view'
export const DescriptionCallout = DescriptionCalloutSchema.extend({ addNodeView: () => ReactNodeViewRenderer(CalloutView) })
