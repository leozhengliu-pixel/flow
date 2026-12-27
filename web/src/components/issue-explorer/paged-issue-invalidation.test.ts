import { expect, it } from 'vitest'
import { makeIssue } from '@/test/fixtures'
import { issueMayMatchQuery } from './paged-issue-invalidation'

it('recognizes workflow type filters as well as concrete status IDs',()=>{
  const issue=makeIssue()
  expect(issueMayMatchQuery(issue,{filter:{field:'status',operator:'in',values:['unstarted','started']}},{teamSettings:{}})).toBe(true)
  expect(issueMayMatchQuery(issue,{filter:{field:'status',values:[issue.state.id]}},{teamSettings:{}})).toBe(true)
  expect(issueMayMatchQuery(issue,{filter:{field:'status',operator:'notIn',values:['started']}},{teamSettings:{}})).toBe(false)
})

it('treats empty top-level ID arrays as unrestricted like the records API',()=>{
  expect(issueMayMatchQuery(makeIssue(),{teamId:[],projectId:[],stateId:[]},{teamSettings:{}})).toBe(true)
})

it('keeps selected open issues eligible when priority changes in a Focus group', () => {
  const query = { filter: { field: 'statusType', operator: 'notIn', values: ['completed', 'canceled'] } }
  const issue = makeIssue({ priority: 4 })
  expect(issueMayMatchQuery(issue, query, { teamSettings: {} }, () => false)).toBe(true)
  expect(issueMayMatchQuery({ ...issue, state: { ...issue.state, type: 'completed' } }, query, { teamSettings: {} }, () => false)).toBe(false)
})

it('checks empty labels and negated label groups', () => {
  const match = (labels: string[]) => issueMayMatchQuery(makeIssue({ labels: [] }),
    { filter: { not: { field: 'labels', operator: 'includesAll', values: labels } } }, { teamSettings: {} })
  expect(match([''])).toBe(false)
  expect(match(['a', 'b'])).toBe(true)
  expect(issueMayMatchQuery(makeIssue({ labels: [] }), { filter: { field: 'labels', values: [''] } }, { teamSettings: {} })).toBe(true)
  expect(issueMayMatchQuery(makeIssue(), { filter: { not: { field: 'unknown' } } }, { teamSettings: {} })).toBe(true)
})
