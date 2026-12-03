import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import { expect, type Page } from '@playwright/test'
import type { Project, ProjectResource, TeamPinnedResource } from '../src/types/flow'

async function openAddLink(page: Page, phone: boolean) {
  const trigger = page.getByRole('button', { name: /Add document or link|添加文档或链接/ })
  const add = page.getByRole('menuitem', { name: /^(Add a link|添加链接)/ })
  if (phone) {
    await trigger.tap()
    await add.tap()
  } else {
    await trigger.click()
    await add.click()
  }
  return page.getByRole('dialog')
}

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  const projectTest = test.extend<{ project: Project }>({
    project: async ({ request, workspaceKey }, provide) => {
      const bootstrap = await workspaceBootstrap(request, workspaceKey)
      const response = await request.post('/api/projects', { headers: workspaceHeaders(workspaceKey), data: { name: 'Project resources', teamIds: [bootstrap.teams[0].id] } })
      expect(response.status()).toBe(201)
      await provide(await response.json() as Project)
    },
  })

  async function openProject(page: Page, path: string) {
    await page.goto(path)
    await expect(page.locator('.project-overview__resources')).toBeVisible()
    if (profile.phone) {
      const details = page.getByRole('button', { name: /Close project details|关闭项目详情/ })
      if (await details.isVisible()) await details.click()
    }
  }

  projectTest('shows the localized project link dialog title', async ({ page, project, workspaceKey }) => {
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await openProject(page, `/${workspaceKey}/project/${project.slugId}/overview`)
    const dialog = await openAddLink(page, profile.phone)
    await expect(dialog).toHaveAccessibleName(profile.locale === 'zh-CN' ? '向项目添加链接' : 'Add link to project')
    await expect(dialog.getByRole('button', { name: /^(Add link|添加链接)$/ })).toBeDisabled()
    await expect(dialog.getByLabel(/^(URL|网址)$/)).toBeFocused()
    await expectAcceptanceAppearance(page, profile)
    await acceptanceShot(page, 'project-link-dialog', profile.name)
    const title = '项目'
    await dialog.getByLabel(/^(URL|网址)$/).fill('https://example.test/')
    await dialog.getByRole('textbox').nth(1).fill(title)
    await dialog.getByRole('button', { name: /^(Add link|添加链接)$/ }).click()
    await expect(dialog).toBeHidden()
    await page.getByRole('button', { name: `${title} actions` }).click()
    await page.getByRole('menuitem', { name: /^(Edit|编辑)$/ }).click()
    await expect(dialog).toHaveAccessibleName(profile.locale === 'zh-CN' ? '编辑项目链接' : 'Edit project link')
    await expect(dialog.getByLabel(/^(URL|网址)$/)).toHaveValue('https://example.test/')
    await acceptanceShot(page, 'project-link-edit', profile.name)
  })

  projectTest('shows a project link in Team resources until the pin is removed', async ({ page, request, project, workspaceKey }) => {
    const headers = workspaceHeaders(workspaceKey)
    const team = (await workspaceBootstrap(request, workspaceKey)).teams[0]
    const projectPath = `/${workspaceKey}/project/${project.slugId}/overview`
    const teamPath = `/${workspaceKey}/team/${team.key}/overview`
    const resources = `/api/teams/${team.id}/resources`
    const projectResources = `/api/projects/${project.id}/resources`
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await openProject(page, projectPath)
    const dialog = await openAddLink(page, profile.phone)
    const url = 'https://example.test/project-handbook'
    const title = '项目手册 Harbor Project Handbook'
    await dialog.getByLabel(/^(URL|网址)$/).fill(url)
    await dialog.getByRole('textbox').nth(1).fill(title)
    const post = page.waitForResponse(response => response.url().endsWith(projectResources) && response.request().method() === 'POST')
    await dialog.getByRole('button', { name: /^(Add link|添加链接)$/ }).click()
    const response = await post
    expect(response.status()).toBe(201)
    const link = await response.json() as ProjectResource
    const togglePin = async (checked: boolean) => {
      await page.getByRole('button', { name: `${title} actions` }).click()
      await page.getByRole('menuitem', { name: /Pin to team|固定到团队/ }).press('ArrowRight')
      const pin = page.getByRole('menuitemcheckbox').filter({ hasText: team.name })
      await expect(pin).toHaveAttribute('aria-checked', String(checked))
      if (checked && profile.name === 'phone-zh-CN-dark') await acceptanceCrop(pin, 'project-link-pinned')
      const update = page.waitForResponse(response => response.url().endsWith(`${projectResources}/${link.id}`) && response.request().method() === 'PATCH')
      await pin.click()
      const reply = await update
      expect(reply.status()).toBe(200)
      return (await reply.json() as ProjectResource).pinnedTeamIds
    }
    expect(await togglePin(false)).toContain(team.id)
    const readPins = async () => {
      const response = await request.get(resources, { headers })
      expect(response.ok()).toBe(true)
      return (await response.json() as { resources: TeamPinnedResource[] }).resources.filter(item => item.url === url)
    }
    expect(await readPins()).toHaveLength(1)
    await page.goto(teamPath)
    const row = page.locator(`a.team-resource-row[href="${url}"]`)
    await expect(row).toHaveText(title)
    await page.reload()
    await expect(row).toBeVisible()
    await expectAcceptanceAppearance(page, profile)
    await acceptanceShot(page, 'team-project-link', profile.name)
    if (!profile.phone) {
      await row.click({ button: 'right' })
      const copy = page.getByRole('menuitem', { name: /^(Copy link|复制链接)$/ })
      await expect(copy).toBeVisible()
      await expect(page.getByRole('menuitem', { name: /^(Edit|编辑|Unpin|取消固定|Delete|删除)$/ })).toHaveCount(0)
      if (profile.name === 'desktop-en-US-light') await acceptanceCrop(page.getByRole('menu'), 'team-project-link-menu')
      await page.keyboard.press('Escape')
    }
    await openProject(page, projectPath)
    expect(await togglePin(true)).not.toContain(team.id)
    expect(await readPins()).toHaveLength(0)
  })
})
