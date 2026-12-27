import type { BootstrapData, SavedView, SearchResult } from '@/types/flow'
import { customerPath, documentPath, initiativePath, issuePath, memberProfileHandle, memberProfilePath, projectPath, projectSavedViewPath, pulseViewPath, releasePath, releasePipelinesPath, savedViewPathId, teamProjectsSavedViewPath, teamSavedViewPath, projectsSavedViewPath, workspaceSavedViewPath } from './app-routes'

export function searchResultLink(data: BootstrapData, result: SearchResult, views?: ReadonlyMap<string, SavedView>): string {
  const workspace=data.workspace.urlKey
  if (result.type === 'issue' && result.identifier && result.title.includes('.')) return issuePath(workspace, { identifier: result.identifier, title: result.title })
  const saved = result.type === 'view' && views?.get(result.id)
  if (saved) return savedViewLink(data, saved)
  if(result.url?.startsWith(`/${encodeURIComponent(workspace)}/`) && !result.url.includes('\\')) {
    const parsed = new URL(result.url, 'https://flow.invalid')
    // Browsers normalize literal and encoded dot segments before navigating.
    if(parsed.origin === 'https://flow.invalid' && parsed.pathname.startsWith(`/${encodeURIComponent(workspace)}/`))return `${parsed.pathname}${parsed.search}${parsed.hash}`
  }
  if(result.type==='issue')return issuePath(workspace,{identifier:result.identifier??result.id,title:result.title})
  if(result.type==='project')return projectPath(workspace,{slugId:result.slugId??data.projects.find(item=>item.id===result.id)?.slugId??result.id})
  if(result.type==='initiative')return initiativePath(workspace,{slugId:result.slugId??data.initiatives.find(item=>item.id===result.id)?.slugId??result.id})
  if(result.type==='document'){
    const document=data.documents.find(item=>item.id===result.id)
    if(!document&&!result.slugId&&result.parentId&&result.parentType==='project')return projectPath(workspace,{slugId:data.projects.find(item=>item.id===result.parentId)?.slugId??result.parentId})
    if(!document&&!result.slugId&&result.parentId&&result.parentType==='initiative')return initiativePath(workspace,{slugId:data.initiatives.find(item=>item.id===result.parentId)?.slugId??result.parentId})
    return documentPath(workspace,{slugId:result.slugId??document?.slugId??result.id})
  }
  if (result.type === 'member') {
    const user = data.users.find(item => item.id === result.id)
    return memberProfilePath(workspace, user ? memberProfileHandle(user) : result.id)
  }
  if(result.type==='customer')return customerPath(workspace,{id:result.id,name:result.title})
  if(result.type==='release'){
    const release=data.releases.find(item=>item.id===result.id),pipeline=data.releasePipelines.find(item=>item.id===release?.pipelineId)
    return release&&pipeline?releasePath(workspace,pipeline.slugId,release.slugId):releasePipelinesPath(workspace)
  }
  return workspaceSavedViewPath(workspace, result.slugId || result.id)
}

export function savedViewLink(data: BootstrapData, view: SavedView) {
  const workspace = data.workspace.urlKey
  const id = savedViewPathId(view)
  if (view.resource === 'pulse') return pulseViewPath(workspace, view.id)
  if (view.resource === 'initiativeProjects') {
    for (const filter of Array.isArray(view.filters) ? view.filters : []) {
      if (!filter || typeof filter !== 'object' || !('field' in filter) || filter.field !== 'initiative') continue
      if (!('values' in filter) || !Array.isArray(filter.values)) continue
      const parent = filter.values[0]
      if (typeof parent === 'string' && parent) {
        const initiative = data.initiatives.find(item => item.id === parent)
        if (initiative) return initiativePath(workspace, initiative, 'view', view.id)
      }
    }
    return workspaceSavedViewPath(workspace, id)
  }
  const team = view.teamId && data.teams.find(item => item.id === view.teamId)
  if (view.resource === 'projects') return team ? teamProjectsSavedViewPath(workspace, team.key, id) : projectsSavedViewPath(workspace, id)
  if (view.projectId) {
    const project = data.projects.find(item => item.id === view.projectId)
    return projectSavedViewPath(workspace, project?.slugId || view.projectId, id)
  }
  return team ? teamSavedViewPath(workspace, team.key, id) : workspaceSavedViewPath(workspace, id)
}
