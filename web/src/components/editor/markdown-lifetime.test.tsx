import { render, waitFor } from '@testing-library/react'
import { marked } from 'marked'
import { MemoryRouter } from 'react-router-dom'
import { expect, it } from 'vitest'
import { RichComment } from '@/components/activity/rich-comment'
import { AgentRichText } from '@/components/agent/agent-rich-text'
import { IssueDescriptionEditor } from '@/components/issue/issue-description-editor'
import { LoopInstructionsEditor } from '@/components/loops/loop-instructions-editor'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { Composer } from './composer'

it('leaves the shared Markdown tokenizer lists unchanged when editors close', async () => {
  const counts = () => [marked.defaults.extensions?.inline?.length ?? 0, marked.defaults.extensions?.block?.length ?? 0]
  const before = counts()
  const view = render(<I18nProvider><MemoryRouter><TooltipProvider>
    <IssueDescriptionEditor value="Description"/><Composer/><RichComment body="Comment"/>
    <AgentRichText content="**Reply**"/><LoopInstructionsEditor data={makeBootstrap()} value="Write" ariaLabel="Instructions"/>
  </TooltipProvider></MemoryRouter></I18nProvider>)
  await waitFor(() => expect(view.container.querySelectorAll('.ProseMirror')).toHaveLength(5))
  view.unmount()
  expect(counts()).toEqual(before)
})
