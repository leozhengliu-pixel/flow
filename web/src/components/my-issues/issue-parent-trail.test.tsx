import { render } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { IssueParentTrail } from './my-issues-list'

// `ancestors` runs nearest parent first, as issueHierarchyFields builds it.
const parent = { id: 'b', identifier: 'TST-2', title: 'Parent' }
const grandparent = { id: 'a', identifier: 'TST-1', title: 'Grandparent' }
const root = { id: 'r', identifier: 'TST-0', title: 'Root' }

const titles = (container: HTMLElement) => [...container.querySelectorAll('span > span')].map(item => item.textContent?.replace('›', ''))

describe('issue parent trail', () => {
  it('reads outermost first on board cards for 1, 2 and 3 levels', () => {
    expect(titles(render(<IssueParentTrail board ancestors={[parent]}/>).container)).toEqual(['Parent'])
    expect(titles(render(<IssueParentTrail board ancestors={[parent, grandparent]}/>).container)).toEqual(['Grandparent', 'Parent'])
    expect(titles(render(<IssueParentTrail board ancestors={[parent, grandparent, root]}/>).container)).toEqual(['Root', 'Grandparent', 'Parent'])
  })

  it('shows only the nearest parent on list rows', () => {
    expect(titles(render(<IssueParentTrail ancestors={[parent, grandparent, root]}/>).container)).toEqual(['Parent'])
  })
})
