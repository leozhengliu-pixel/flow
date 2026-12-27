import { render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { loadChineseDictionary } from '@/i18n/translate'
import { ToastCard } from '@/components/ui/toast-card'
import { deleteLimitMessage } from './issue-explorer-model'

it('shows the bulk deletion limit in Chinese', async () => {
  await loadChineseDictionary()
  localStorage.setItem('flow:locale', 'zh-CN')
  render(<I18nProvider><ToastCard id="limit" content={{ kind: 'error', title: deleteLimitMessage, entities: [], links: [], closeButton: false }}/></I18nProvider>)
  expect(await screen.findByText(/最多.*1,000.*子事项/)).toBeVisible()
})
