import { parseAppRoute } from "./app-routes"
import { issueBreadcrumbs } from "./issue-navigation-context"
import {expect,it} from 'vitest'
import {makeBootstrap} from '@/test/fixtures'
import {searchResultLink} from './search-result-link'

it('navigates uncached issue results and server-provided entity slugs',()=>{
 const data=makeBootstrap({issues:[],projects:[],documents:[],savedViews:[]})
 expect(searchResultLink(data,{id:'unloaded',type:'issue',identifier:'TST-80000',title:'Found issue',score:1})).toBe('/workspace/issue/TST-80000/found-issue')
 expect(searchResultLink(data,{id:'unloaded',type:'project',slugId:'found-project',title:'Found project',score:1})).toBe('/workspace/project/found-project/overview')
 expect(searchResultLink(data,{id:'unloaded',type:'document',url:'/workspace/document/a-document',title:'Doc',score:1})).toBe('/workspace/document/a-document')
})
it('rejects external or another workspace URL returned by a search result',()=>{
 const data=makeBootstrap({issues:[]}),result={id:'id',type:'issue' as const,identifier:'TST-1',title:'Safe',score:1}
 for(const url of ['https://example.test/','//example.test/','/other/issue/TST-1','/workspace/\\example.test','/workspace/../other/issue/TST-1','/workspace/%2e%2e/other/issue/TST-1','/workspace/.%2e/other/issue/TST-1'])expect(searchResultLink(data,{...result,url})).toBe('/workspace/issue/TST-1/safe')
})

it('opens the member handle and keeps that member in the issue trail', () => {
  const data = makeBootstrap()
  const user = { ...data.viewer, username: 'owner', name: 'Sam', displayName: 'Sam R' }
  data.users = [{ ...user, id: 'other', username: 'other', name: 'owner', displayName: 'Other' }, user]
  const path = searchResultLink(data, { id: user.id, type: 'member', title: user.name, score: 1 })
  expect.soft(parseAppRoute(path)).toMatchObject({ kind: 'member-profile', username: 'owner' })
  expect(issueBreadcrumbs(data, data.issues[0], path).at(-1)).toMatchObject({ label: user.displayName, href: path })
})

it.each(['..', 'index.js', 'a'.repeat(79) + '𐀀'])('keeps the issue identifier for a title of %s', title => {
  const data = makeBootstrap()
  const result = { type: 'issue' as const, identifier: 'TST-1', title, id: 'one', score: 1 }
  for (const url of [undefined, '/workspace/issue/TST-1/' + encodeURIComponent(title)]) {
    const address = new URL(searchResultLink(data, { ...result, url }), location.origin)
    expect(parseAppRoute(address.pathname)).toMatchObject({ kind: 'issue', identifier: result.identifier })
    expect(address.pathname).not.toMatch(/\.js$/)
  }
})
