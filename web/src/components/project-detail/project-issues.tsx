import { useServerDraft } from "@/hooks/use-server-draft";
import { agentsAvailable } from "@/lib/agent-members";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useLatestRef, useStableCallback } from "@/hooks/use-latest-ref";
import { useBulkChoices } from "@/lib/issue-label-choices";
import { useDepsSnapshot } from "@/hooks/use-deps-snapshot";
import * as Dialog from "@radix-ui/react-dialog";
import { Plus, Trash2, X } from "lucide-react";
import { MilestoneProgressIcon } from "@/components/issue/milestone-progress-icon";
import { isMilestoneDateOverdue, milestoneIssueProgress, milestoneTotalProgress } from "@/components/issue/milestone-progress";
import { useOptionalTranslate } from "@/i18n/i18n";
import { toast } from "@/lib/toast";
import { DisplayMenuActionRow, MyIssuesDisplayMenu } from "@/components/my-issues/my-issues-display-menu";
import { issueDisplayEqual } from "@/components/my-issues/my-issues-display-defaults";
import { MyIssuesFilterMenu } from "@/components/my-issues/my-issues-filter-menu";
import { FilterIcon as Filter } from "@/components/ui/view-action-icons";
import { MyIssuesFilterBar } from "@/components/my-issues/my-issues-filter-bar";
import { AdvancedFilterChip } from "@/components/issue-explorer/advanced-filter-editor";
import { advancedFilterTree, createAdvancedFilter } from "@/components/issue-explorer/advanced-filter";
import {
  filterValues,
  issueFiltersToQueryAst,
  toggleFilterOption,
  updateFilterOperator,
  updateFilterValues,
  type MyIssuesAppliedFilter,
} from "@/components/my-issues/my-issues-filter-types";
import {
  ISSUE_FILTER_LABELS,
  applyExplorerFilters,
  createExplorerRowCache,
  explorerFilterOptions,
  explorerDueDateOptions,
  deleteIssueSelection, executeExplorerBulkAction,
  readBulkIssues,
  explorerBoardGroupUpdate,
  explorerBulkOptions,
  explorerPropertyOptions,
  assigneeContextOptions,
  explorerUpdateForProperty,
  issueHierarchyFields,
  issueToExplorerRow,
} from "@/components/issue-explorer/issue-explorer-model";
import { buildIssueGroups, nestIssueRows, groupDescriptors, groupMoveUpdate, groupSummaries, focusCasesKey, labelGroupOptions, needsScopedIssueDisplay, pagedDisplayQuery, type IssueGroupSummary } from "@/components/issue-explorer/issue-grouping";
import { useScopedIssueRecords } from "@/hooks/use-scoped-issue-records";
import { boundedIssueSequence } from "@/lib/navigation-context";
import { MyIssuesBulkActionBar } from "@/components/my-issues/my-issues-bulk-action-bar";
import { IssueRowActionsProvider } from "@/components/my-issues/issue-row-actions";
import {
  MyIssuesList,
  type MyIssuesContextAction,
  type MyIssuesEditableProperty,
  type MyIssuesRowData,
  type MyIssuesRowPropertyOptions,
} from "@/components/my-issues/my-issues-list";
import type {
  MyIssuesDisplayOptions,
  MyIssuesFilterKey,
  MyIssuesFilterOption,
  MyIssuesProperty,
} from "@/components/my-issues/my-issues-surface";
import { IssueBoard } from "@/components/issue-explorer/issue-board";
import { PagedIssueList } from "@/components/issue-explorer/paged-issue-list";
import { currentReadSession } from "@/lib/api-client";
import type { IssueQueryInput } from "@/lib/api";
import { ViewIconPicker } from "@/components/views/view-icon-picker";
import type {
  BootstrapData,
  Issue,
  ProjectMilestone,
  SavedView,
} from "@/types/flow";
import type { ProjectDetailProps } from "./project-detail-types";
import { DEFAULT_PROJECT_ISSUE_DISPLAY } from "./project-issue-display";
import { PRIORITY_LABELS } from "./project-detail-types";

export type ProjectIssueFilters = MyIssuesAppliedFilter[];
export type ProjectIssueProperty = MyIssuesProperty;

export function ProjectIssueFilterMenu({
  issueData,
  projectId,
  filters,
  issues,
  onChange,
}: {
  issueData?: BootstrapData;
  projectId?: string;
  filters: ProjectIssueFilters;
  issues: Issue[];
  onChange: (filters: ProjectIssueFilters) => void;
}) {
  const [open, setOpen] = useState(false);
  const options = useMemo(
    () => (open && issueData ? explorerPropertyOptions(issueData, issues) : undefined),
    [open, issueData, issues],
  );
  const t = useOptionalTranslate();
  const count = filters.length;
  const activeFilters = open ? filters : undefined;
  const scope = useMemo(() => open && issueData && projectId ? { data: issueData, query: { projectId } } : undefined,
    [open, issueData, projectId]);
  const toggle = useStableCallback((field: MyIssuesFilterKey, option: MyIssuesFilterOption) => {
    const label = ISSUE_FILTER_LABELS[field];
    if (label) onChange(toggleFilterOption(filters, field, label, option));
  });
  const advanced = useStableCallback(() => onChange([...filters, createAdvancedFilter()]));
  return useMemo(() => (
    <MyIssuesFilterMenu
      scope="project"
      filters={activeFilters}
      onOpenChange={setOpen}
      onToggle={toggle}
      onAdvanced={advanced}
      open={open}
      options={(field) => (options ? explorerFilterOptions(field, options) : undefined)}
      issueCountScope={scope}
      trigger={
        <button
          aria-label={t("Add filter")}
          className="project-detail-page__toolbar-button ui-pill"
          data-active={count > 0}
          type="button"
        >
          <Filter size={14} />
          {count > 0 && <i>{count}</i>}
        </button>
      }
    />
  ), [activeFilters, advanced, count, open, options, scope, t, toggle]);
}

export function ProjectIssueDisplayMenu({
  display,
  onChange,
  issueData,
  issues = [],
  filters = [],
  issueGroups,
  teamIds,
  insightsOpen = false,
  onInsightsOpenChange,
}: {
  display: MyIssuesDisplayOptions;
  onChange: (display: MyIssuesDisplayOptions) => void;
  issueData?: ProjectDetailProps["issueData"];
  issues?: Issue[];
  filters?: MyIssuesAppliedFilter[];
  issueGroups?: IssueGroupSummary[];
  teamIds?: string[];
  insightsOpen?: boolean;
  onInsightsOpenChange?: (open: boolean) => void;
}) {
  const [open, setOpen] = useState(false);
  // The triage toggle appears when a team in the project uses triage.
  const projectTeams = issueData?.issueCollectionPaged ? teamIds ?? [] : issues.map(issue => issue.team.id);
  const projectDisplayToggles: "triage"[] = projectTeams.some(id => issueData?.teamSettings?.[id]?.triageEnabled) ? ["triage"] : [];
  // Group ordering panel (the reference app ViewOptionsGroupsPanel): the groups this view currently shows.
  const groups = useMemo(() => {
    if (!open || !issueData) return [];
    if (issueData.issueCollectionPaged) return issueGroups ?? [];
    const rows = applyExplorerFilters(issues, filters, issueData).map((issue) => issueToExplorerRow(issue, issueData.workspace.urlKey, issueData.issues, issueData));
    return groupSummaries(buildIssueGroups(rows, { ...display, hiddenGroupIds: [] }, { data: issueData }));
  }, [display, filters, issueData, issueGroups, issues, open]);
  return (
    <MyIssuesDisplayMenu
      hiddenProperties={["project"]}
      hideSplit
      toggles={projectDisplayToggles}
      groups={groups}
      labelGroupOptions={issueData ? labelGroupOptions(issueData) : []}
      modified={!issueDisplayEqual(display, DEFAULT_PROJECT_ISSUE_DISPLAY)}
      onReset={() => onChange(DEFAULT_PROJECT_ISSUE_DISPLAY)}
      phoneIssueMenu
      phoneExtraActions={<DisplayMenuActionRow label="Insights" checked={insightsOpen} onChange={value => onInsightsOpenChange?.(value)} />}
      resetLabel="Reset to default"
      onChange={onChange}
      onOpenChange={setOpen}
      open={open}
      options={display}
    />
  );
}

export function ProjectIssueFilterBar({
  issueData,
  filters,
  issues,
  onChange,
}: {
  issueData?: BootstrapData;
  filters: ProjectIssueFilters;
  issues: Issue[];
  onChange: (filters: ProjectIssueFilters) => void;
}) {
  const options = useMemo(
    () => (filters.length && issueData ? explorerPropertyOptions(issueData, issues) : undefined),
    [filters.length, issueData, issues],
  );
  return (
    <MyIssuesFilterBar
      filters={filters}
      filterOptions={(filter) => (options ? explorerFilterOptions(filter.field, options) : undefined)}
      onClear={() => onChange([])}
      onOperatorChange={(id, operator) =>
        onChange(updateFilterOperator(filters, id, operator))
      }
      onRemove={(id) => onChange(filters.filter((filter) => filter.id !== id))}
      onValuesChange={(id, values) =>
        onChange(updateFilterValues(filters, id, values))
      }
      renderFilter={(filter) =>
        filter.field === "advanced" ? (
          <AdvancedFilterChip
            key={filter.id}
            defaultOpen={!advancedFilterTree(filter).items.length}
            filter={filter}
            filterOptions={(field) => (options ? explorerFilterOptions(field, options) : undefined)}
            onChange={(tree) => onChange(filters.map((item) => (item.id === filter.id ? { ...item, tree } : item)))}
            onRemove={() => onChange(filters.filter((item) => item.id !== filter.id))}
          />
        ) : undefined
      }
    />
  );
}

export function ProjectNewView({
  display,
  filters,
  onCreateSavedView,
  onDisplayChange,
  onFiltersChange,
  onTabChange,
  onOpenSavedView,
  onUpdateSavedView,
  project,
  projectIssues,
  savedView,
  editingView,
  ...props
}: ProjectDetailProps & {
  projectIssues: Issue[];
  filters: ProjectIssueFilters;
  display: MyIssuesDisplayOptions;
  onFiltersChange: (filters: ProjectIssueFilters) => void;
  onDisplayChange: (display: MyIssuesDisplayOptions) => void;
  savedView?: SavedView;
  editingView?: boolean;
}) {
  const t = useOptionalTranslate();
  const nameInput = useRef<HTMLInputElement>(null);
  const openedSettings = useDepsSnapshot([JSON.stringify([savedView?.filters, savedView?.display])], () => ({ filters: filters.map(filterSnapshot), display }));
  const [name, setName] = useServerDraft(savedView?.name ?? "", "until-close");
  const [saving, setSaving] = useState(false);
  const [issueGroups, setIssueGroups] = useState<IssueGroupSummary[]>();
  const [icon, setIcon] = useServerDraft(savedView?.icon || "CustomView", "until-close");
  const [color, setColor] = useServerDraft(savedView?.color || "#8a8f98", "until-close");
  if (saving) { onFiltersChange = () => {}; onDisplayChange = () => {}; }
  const save = async () => {
    if (saving) return;
    setSaving(true);
    try {
      const input = {
        name: name.trim() || "All issues",
        description: savedView?.description ?? "",
        resource: "issues" as const,
        projectId: project.id,
        scope: "workspace" as const,
        view: "all" as const,
        icon,
        color,
        filters: filters.map(filterSnapshot),
        display: displaySnapshot(display),
      };
      if (savedView && input.name === savedView.name.trim() && icon === (savedView.icon || "CustomView") && color.toLowerCase() === (savedView.color || "#8a8f98").toLowerCase() &&
        issueDisplayEqual(display, openedSettings.display) && JSON.stringify(input.filters) === JSON.stringify(openedSettings.filters)) return onOpenSavedView ? onOpenSavedView(savedView) : onTabChange("issues");
      const created =
        savedView && onUpdateSavedView
          ? await onUpdateSavedView(savedView.id, input)
          : await onCreateSavedView(input);
      if (!nameInput.current) return;
      toast.success(t("Project view saved"));
      if (onOpenSavedView) onOpenSavedView(created);
      else onTabChange("issues");
    } catch (error) {
      toast.error(t("Could not save project view"), {
        description: error instanceof Error ? error.message : undefined,
      });
    } finally {
      setSaving(false);
    }
  };
  return (
    <div className="project-new-view" data-paged={props.issueData?.issueCollectionPaged || undefined}>
      <div className="project-new-view__name">
        <ViewIconPicker
          disabled={saving}
          color={color}
          icon={icon}
          onChange={next => {
            if (next.icon !== icon) setIcon(next.icon);
            if (next.color !== color.toLowerCase()) setColor(next.color);
          }}
          triggerClassName="project-new-view__icon"
        />
        <input
          autoFocus
          ref={nameInput} readOnly={saving}
          aria-label="View name"
          onChange={(event) => setName(event.target.value)}
          onKeyDown={(event) => {
            if (event.nativeEvent.isComposing) return;
            if ((event.metaKey || event.ctrlKey) && event.key === "Enter")
              void save();
          }}
          placeholder="All issues"
          value={name}
        />
        <button
          onClick={() => {
            if (savedView && onOpenSavedView) onOpenSavedView(savedView);
            else onTabChange("issues");
          }}
          type="button"
        >
          Cancel
        </button>
        <button
          className="is-save"
          disabled={saving}
          onClick={() => void save()}
          type="button"
        >
          {saving ? "Saving…" : editingView ? "Save changes" : "Save"}
        </button>
      </div>
      <div className="project-new-view__tools" inert={saving}>
        <ProjectIssueFilterMenu
          issueData={props.issueData}
          projectId={project.id}
          filters={filters}
          issues={projectIssues}
          onChange={onFiltersChange}
        />
        <ProjectIssueDisplayMenu display={display} onChange={onDisplayChange} issueData={props.issueData} issues={projectIssues} filters={filters} issueGroups={issueGroups} teamIds={project.teamIds} />
      </div>
      <ProjectIssues
        {...props}
        onUpdateSavedView={onUpdateSavedView}
        onOpenSavedView={onOpenSavedView}
        project={project}
        projectIssues={projectIssues}
        filters={filters}
        display={display}
        onCreateSavedView={onCreateSavedView}
        onDisplayChange={onDisplayChange}
        onGroupSummariesChange={setIssueGroups}
        onFiltersChange={onFiltersChange}
        onTabChange={onTabChange}
      />
    </div>
  );
}

export function ProjectIssues({
  issueData,
  issueSummary,
  workflowStates,
  cycles,
  display,
  filters,
  issues,
  labels,
  labelGroups,
  milestoneScope,
  onClearMilestoneScope,
  onCreateIssue,
  onDeleteIssues,
  onDisplayChange,
  onFiltersChange,
  onGroupSummariesChange,
  onOpenIssue,
  onUpdateIssue,
  project,
  projects,
  projectIssues,
  users,
}: ProjectDetailProps & {
  projectIssues: Issue[];
  filters: ProjectIssueFilters;
  display: MyIssuesDisplayOptions;
  milestoneScope?: ProjectMilestone;
  onClearMilestoneScope?: () => void;
  onDisplayChange?: (display: MyIssuesDisplayOptions) => void;
  onFiltersChange: (filters: ProjectIssueFilters) => void;
  onGroupSummariesChange?: (groups: IssueGroupSummary[]) => void;
}) {
  const t = useOptionalTranslate();
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [deleteTarget, setDeleteTarget] = useState<Issue>();
  const [loadedIssues, setLoadedIssues] = useState<Issue[]>([]);
  // The paged query below reads the latest data but rebuilds only on filter/display changes (a new object per data refresh would refetch).
  // Paged pages only hold a slice of the project, so rely on the server-side project summary total.
  const projectHasNoIssues = issueData?.issueCollectionPaged ? issueSummary?.total === 0 : projectIssues.length === 0;
  const showProjectIntro = !milestoneScope && projectHasNoIssues;
  const focusKey = issueData ? focusCasesKey(display, issueData) : '';
  const defaultLabelGroupId = issueData ? labelGroupOptions(issueData)[0]?.id : undefined;
  const triageTeamIds = (issueData?.teams ?? []).filter(team => issueData?.teamSettings?.[team.id]?.triageEnabled).map(team => team.id);
  const pagedQuery = useDepsSnapshot<IssueQueryInput>([project.id, milestoneScope, filters, display, focusKey, defaultLabelGroupId], () => {
    const { sort, direction, groupBy, groupCases, labelGroupId, archived, conditions } = pagedDisplayQuery(display, Date.now(), triageTeamIds, focusKey ? issueData : undefined, defaultLabelGroupId);
    if (milestoneScope) conditions.push({ field: 'projectMilestoneId', values: [milestoneScope.id] });
    return { projectId: project.id, archived, groupBy, groupCases, labelGroupId, sort, direction, filter: { and: [issueFiltersToQueryAst(filters, issueData ? { data: issueData } : undefined), ...conditions] } };
  });
  const scopedDisplay = Boolean(issueData?.issueCollectionPaged) && needsScopedIssueDisplay(display);
  const scoped = useScopedIssueRecords(issueData, { ...pagedQuery, groupBy: undefined, groupCases: undefined, labelGroupId: undefined }, undefined, scopedDisplay, true);
  const usesPagedList = issueData?.issueCollectionPaged && !scopedDisplay;
  const visible = useMemo(
    () => scopedDisplay ? scoped.issues : applyExplorerFilters(projectIssues, filters, issueData),
    [scopedDisplay, scoped.issues, filters, issueData, projectIssues],
  );
  const sourceStates = useMemo(() => workflowStates ?? issues.map((issue) => issue.state), [workflowStates, issues]);
  const allStates = useMemo(
    () =>
      uniqueById(sourceStates).filter(state => !state.teamId || project.teamIds.includes(state.teamId)).sort(
        (left, right) => left.position - right.position,
      ),
    [sourceStates, project.teamIds],
  );
  const allGroups = useMemo(() => {
    const cycleNames = new Map((cycles ?? []).map(cycle => [cycle.id, cycle.name]));
    const hierarchy = scopedDisplay ? scoped.hierarchy : issueData?.issues;
    const rows = visible.map(issue => issueData ? issueToExplorerRow(issue, issueData.workspace.urlKey, hierarchy, issueData) : { ...toRowData(issue, visible), cycleName: cycleNames.get(issue.cycleId ?? '') });
    return buildIssueGroups(rows, display, { data: issueData, states: allStates });
  }, [allStates, cycles, display, issueData, scoped.hierarchy, scopedDisplay, visible]);
  const scopedSummary = !usesPagedList && issueData?.issueCollectionPaged && onGroupSummariesChange
    ? JSON.stringify(groupSummaries(allGroups)) : undefined;
  useEffect(() => {
    if (scopedSummary) onGroupSummariesChange?.(JSON.parse(scopedSummary));
  }, [onGroupSummariesChange, scopedSummary]);
  // The board keeps hidden columns so its Hidden columns panel can list them; the list drops them.
  const groups = useMemo(() => {
    const hidden = new Set(display.hiddenGroupIds);
    return allGroups.filter(group => !hidden.has(group.id) && !hidden.has(group.parentGroupId ?? ''));
  }, [allGroups, display.hiddenGroupIds]);
  const hideBoardGroup = (id: string) => onDisplayChange?.({ ...display, hiddenGroupIds: [...new Set([...display.hiddenGroupIds, id])] });
  const showBoardGroup = (id: string) => onDisplayChange?.({ ...display, hiddenGroupIds: display.hiddenGroupIds.filter(value => value !== id) });
  const rowRecords = usesPagedList ? loadedIssues : visible;
  const cached = useMemo(() => new Map(issues.map(issue => [issue.id, issue])), [issues]);
  const rowIssues = useMemo(() => new Map(rowRecords.map(row => [row.id, (cached.get(row.id)?.version ?? -1) >= row.version ? cached.get(row.id)! : row])), [cached, rowRecords]);
  const labelGroupNames = useMemo(
    () =>
      new Map(
        labelGroups
          .filter((group) => group.resourceType === "issue")
          .map((group) => [group.id, group.name]),
      ),
    [labelGroups],
  );
  const dueDate = dueDateOptions();
  const propertyOptions = useDepsSnapshot<MyIssuesRowPropertyOptions>(
    [allStates, cycles, labelGroupNames, labelGroups, labels, projects, users, dueDate[1].id,
      issueData?.viewerRole, issueData?.workspaceSettings?.invitePermission, issueData?.workspaceSettings?.preventGuestAgents, issueData?.sync?.authzEpoch],
    () => ({
      status: allStates.map((state) => ({
        id: state.id,
        teamId: state.teamId,
        label: state.name,
        kind: "status",
        stateType: state.type,
        color: state.color,
      })),
      priority: [0, 1, 2, 3, 4].map((priority) => ({
        id: String(priority),
        label: PRIORITY_LABELS[priority],
        kind: "priority" as const,
        priority: priority as 0 | 1 | 2 | 3 | 4,
      })),
      assignee: assigneeContextOptions(users.filter((user) => user.active), { allowAgents: !issueData || agentsAvailable(issueData) }),
      dueDate,
      cycle: [{ id: '', label: 'No cycle', kind: 'cycle' as const }, ...(cycles ?? []).map(cycle => ({ id: cycle.id, teamId: cycle.teamId, label: cycle.name, kind: 'cycle' as const }))],
      labels: labels.map((label) => ({
        id: label.id,
        label: label.name,
        kind: "labels" as const,
        color: label.color,
        description: label.description,
        issueCount: label.issueCount,
        scope: label.scope,
        resourceType: label.resourceType,
        groupId: label.groupId,
        groupLabel: label.groupId
          ? labelGroupNames.get(label.groupId)
          : undefined,
        groupColor: label.groupId
          ? labelGroups.find((group) => group.id === label.groupId)?.color
          : undefined,
      })),
      project: [
        { id: "", label: "No project", kind: "project" as const },
        ...projects.map((item) => ({
          id: item.id,
          label: item.name,
          kind: "project" as const,
          color: item.color,
        })),
      ],
    }),
  );
  const changeProperty = async (
    row: MyIssuesRowData,
    property: MyIssuesEditableProperty,
    value: string | string[],
  ) => {
    const input = explorerUpdateForProperty(property, value);
    if (input) await onUpdateIssue(row.id, input);
  };
  const contextAction = (
    row: MyIssuesRowData,
    action: MyIssuesContextAction,
  ) => {
    const issue = rowIssues.get(row.id);
    if (!issue) return;
    if (action === "delete") setDeleteTarget(issue);
    else if (action === "copy" || action === "copyUrl")
      void navigator.clipboard.writeText(
        `${location.origin}/${location.pathname.split("/")[1]}/issue/${issue.identifier}`,
      );
    else if (action === "copyId") void navigator.clipboard.writeText(issue.identifier);
    else if (action === "copyTitle") void navigator.clipboard.writeText(issue.title);
    else if (action === "openIn") onOpenIssue(issue);
  };
  const editReads = useRef<AbortController | null>(null);
  useLayoutEffect(() => {
    const controller = new AbortController();
    editReads.current = controller;
    return () => controller.abort();
  }, []);
  const bulkChoices = useBulkChoices(), latestBulk = useRef(0);
  const [editingLists, setEditingLists] = useState(false);
  const [nestedRoots, setNestedRoots] = useState(new Map<string, Issue>());
  const [selectionRows] = useState(createExplorerRowCache);
  const loadedParents = useMemo(() => new Map(loadedIssues.map(row => [row.id, row.parentId])), [loadedIssues]);
  const retained = useMemo(() => usesPagedList ? [...selected].flatMap(id => rowIssues.get(id) ?? [])
    .filter(issue => (issue.project?.id === project.id || issue.needsDetailRefresh) &&
      (!nestedRoots.has(issue.id) || loadedParents.get(issue.id) === issue.parentId)) : [], [loadedParents, nestedRoots, project.id, rowIssues, selected, usesPagedList]);
  const visibleGroup = useCallback((row: MyIssuesRowData) => {
    if (!issueData || !display.hiddenGroupIds.length) return true;
    const root = nestedRoots.get(row.id);
    const source = root && root.id !== row.id ? issueToExplorerRow(root, issueData.workspace.urlKey, loadedIssues, issueData) : row;
    return groupDescriptors(source, display.grouping, { data: issueData, labelGroupId: display.labelGroupId ?? defaultLabelGroupId })
      .some(group => !display.hiddenGroupIds.includes(group.id));
  }, [defaultLabelGroupId, display, issueData, loadedIssues, nestedRoots]);
  const selectedRows = useMemo(() => usesPagedList && issueData
    ? selectionRows(retained, { ...issueData, issues: retained }).filter(visibleGroup)
    : groups.flatMap(group => group.issues).filter((row, index, all) => selected.has(row.id) && all.findIndex(item => item.id === row.id) === index), [groups, issueData, retained, selected, selectionRows, usesPagedList, visibleGroup]);
  if (usesPagedList && selected.size !== selectedRows.length) setSelected(new Set(selectedRows.map(row => row.id)));
  const latestSelection = useLatestRef(selected);
  const select = (issueId: string, isSelected: boolean) =>
    setSelected((current) => {
      const next = new Set(current);
      if (isSelected) next.add(issueId);
      else next.delete(issueId);
      return next;
    });
  const move = (
    row: MyIssuesRowData,
    sourceGroupId: string,
    targetGroupId: string,
    targetIndex: number,
  ) => {
    const target = groups.find((group) => group.id === targetGroupId);
    const before = target?.issues[targetIndex];
    const after = target?.issues[targetIndex - 1];
    const sortOrder =
      before && after
        ? ((before.sortOrder ?? 0) + (after.sortOrder ?? 0)) / 2
        : before
          ? (before.sortOrder ?? 1) - 1
          : (after?.sortOrder ?? 0) + 1;
    const groupUpdate =
      sourceGroupId === targetGroupId
        ? {}
        : issueData
          ? explorerBoardGroupUpdate(row, display.grouping, targetGroupId, issueData, display.labelGroupId)
          : groupMoveUpdate(row, display.grouping, targetGroupId, { states: allStates, labelGroupId: display.labelGroupId }) ?? {};
    void onUpdateIssue(row.id, { sortOrder, ...groupUpdate }).catch(() => {});
  };

  const content = (
    <div className="project-issues" data-layout={display.layout} data-paged={issueData?.issueCollectionPaged || undefined}>
      {milestoneScope && (
        <div className="project-issues__milestone-scope">
          <MilestoneProgressIcon overdue={isMilestoneDateOverdue(milestoneScope.targetDate)} progress={issueData?.issueCollectionPaged ? milestoneTotalProgress(issueSummary?.milestones[milestoneScope.id]) : milestoneIssueProgress(projectIssues, project.id, milestoneScope.id)} size={13} />
          <span data-i18n-ignore>{milestoneScope.name}</span>
          <button
            aria-label="Clear milestone filter"
            onClick={onClearMilestoneScope}
            type="button"
          >
            <X size={12} />
          </button>
        </div>
      )}
      <ProjectIssueFilterBar
        issueData={issueData}
        filters={filters}
        issues={projectIssues}
        onChange={onFiltersChange}
      />
      {showProjectIntro ? null : issueData && usesPagedList ? <PagedIssueList
        data={issueData} query={pagedQuery} layout={display.layout === 'board' ? 'board' : 'list'}
        onLoadedIssuesChange={rows => {
          const roots = display.layout === "list" && display.nestedSubIssues ? nestIssueRows(rows).roots : new Map<string, Issue>();
          if (rows.length) for (const issue of retained) if (!roots.has(issue.id) && nestedRoots.has(issue.id)) roots.set(issue.id, nestedRoots.get(issue.id)!);
          setNestedRoots(roots);
          setLoadedIssues(rows.length && retained.length ? [...retained, ...rows] : rows);
        }} onOpenIssueRecord={onOpenIssue}
        onGroupSummariesChange={onGroupSummariesChange}
        emptyGroups={allGroups.filter(group => !group.issues.length)} showEmptyGroups={display.showEmptyGroups} groupOrder={display.groupOrder}
        hiddenGroupIds={display.hiddenGroupIds} onHideGroup={hideBoardGroup} onShowGroup={showBoardGroup}
        onMoveIssueRecord={(issue, input) => onUpdateIssue(issue.id, input)}
        collapsedGroupIds={collapsed} displayProperties={display.properties} nestedSubIssues={display.nestedSubIssues}
        propertyOptions={propertyOptions} selectedIds={selected}
        onContextAction={contextAction} onPropertyChange={changeProperty} onSelectIssue={select}
        onCreateIssue={group => onCreateIssue(project.id, milestoneScope?.id, group.createContext)}
        onGroupCollapsedChange={(id, value) => setCollapsed(current => { const next = new Set(current); if (value) next.add(id); else next.delete(id); return next })}
      /> : scoped.loading || scoped.error ? <MyIssuesList groups={[]} loading={scoped.loading} error={scoped.error} onClearError={scoped.retry} /> : (display.layout === "board" ? allGroups : groups).length > 0 &&
        (display.layout === "list" ? (
          <MyIssuesList
            collapsedGroupIds={collapsed}
            displayProperties={display.properties}
            groups={groups}
            hideGroupHeaders={display.grouping === 'none'}
            nestedSubIssues={display.nestedSubIssues}
            propertyOptions={propertyOptions}
            selectedIds={selected}
            onContextAction={contextAction}
            onCreateIssue={(group) => onCreateIssue(project.id, milestoneScope?.id, group.createContext)}
            onGroupCollapsedChange={(groupId, isCollapsed) =>
              setCollapsed((current) => {
                const next = new Set(current);
                if (isCollapsed) next.add(groupId);
                else next.delete(groupId);
                return next;
              })
            }
            onOpenIssue={(row) => {
              const issue = rowIssues.get(row.id);
              // Like the reference, the list order becomes the issue page's "n / total" and J / K sequence.
              if (issue) onOpenIssue(issue, boundedIssueSequence(groups.flatMap(group => group.issues.map(item => item.id)), issue.id));
            }}
            onPropertyChange={changeProperty}
            onSelectIssue={select}
          />
        ) : (
          <IssueBoard
            groups={allGroups}
            showEmptyGroups={display.showEmptyGroups}
            hiddenGroupIds={display.hiddenGroupIds}
            onHideGroup={hideBoardGroup}
            onShowGroup={showBoardGroup}
            onCreateIssue={(group) => onCreateIssue(project.id, milestoneScope?.id, group.createContext)}
            onMove={move}
            onOpenIssue={(row) => {
              const issue = rowIssues.get(row.id);
              // Like the reference, the list order becomes the issue page's "n / total" and J / K sequence.
              if (issue) onOpenIssue(issue, boundedIssueSequence(groups.flatMap(group => group.issues.map(item => item.id)), issue.id));
            }}
            onPropertyChange={changeProperty}
            onSelectIssue={select}
            properties={display.properties}
            propertyOptions={propertyOptions}
            selectedIds={selected}
          />
        ))}
      {showProjectIntro && (
        <ProjectIssuesEmptyState onCreateIssue={() => onCreateIssue(project.id)} />
      )}
      {!usesPagedList && !scoped.loading && !scoped.error && !groups.length && (milestoneScope || (issueSummary?.total ?? projectIssues.length) > 0) && (
        <div className="project-issues__empty">
          <strong>No matching issues</strong>
          <span>Change the filters or create a new issue.</span>
          <button
            onClick={() => onCreateIssue(project.id, milestoneScope?.id)}
            type="button"
          >
            <Plus size={13} />
            Create issue
          </button>
        </div>
      )}
      {issueData ? (
        <MyIssuesBulkActionBar
          selectedIssues={selectedRows}
          loading={editingLists}
          destructiveActions={["archive", "delete"]}
          actionOptions={(action) => explorerBulkOptions(action, explorerPropertyOptions(issueData, projectIssues), { data: issueData, teamIds: selectedRows.map((row) => rowIssues.get(row.id)?.team.id) })}
          onAction={async (action, deleteRows, value) => {
            const submission = ++latestBulk.current;
            const finish = (keep: Set<string>) => submission === latestBulk.current && setSelected(current => new Set([...current].filter(id => !selected.has(id) || keep.has(id))));
            if (action === "labels" && bulkChoices(action, deleteRows, value, finish)) return;
            if (editingLists) return;
            let ids = selectedRows.map(row => row.id);
            const clearActed = () => setSelected(current => { const next = new Set(current); ids.forEach(id => next.delete(id)); return next; });
            const session = AbortSignal.any([currentReadSession(), editReads.current!.signal]);
            // Recheck membership of filtered selections without using the read as a write precondition.
            if (issueData.issueCollectionPaged && action === "subscribers" && (filters.length || milestoneScope || display.nestedSubIssues || display.hiddenGroupIds.length)) {
              const eligible = new Set(ids);
              setEditingLists(true);
              try {
                const missing = ids.map(id => rowIssues.get(id)!).filter(row => row.needsDetailRefresh || row.isSummary);
                await readBulkIssues(missing.map(row => row.id), issueData.workspace.urlKey, session, issue => {
                  const { id, version } = issue;
                  const row = rowIssues.get(id)!;
                  const moved = project.id !== issue.project?.id || row.team.id !== issue.team.id ||
                    (milestoneScope && issue.projectMilestoneId !== milestoneScope.id) || (display.nestedSubIssues && issue.parentId !== row.parentId);
                  if (moved || version < row.version) return eligible.delete(id);
                  if (version !== row.version) {
                    const updated = issueToExplorerRow(issue, issueData.workspace.urlKey, loadedIssues, issueData);
                    const shown = buildIssueGroups([updated], display, { data: issueData }).some(group =>
                      group.issues.length && (usesPagedList ? visibleGroup(updated) : !display.hiddenGroupIds.includes(group.parentGroupId ?? group.id)));
                    if (!shown || !applyExplorerFilters([issue], filters, issueData).length) return eligible.delete(id);
                  }
                });
              } catch { if (!session.aborted) toast.error(t("Could not load issue")); return; }
              finally { setEditingLists(false); }
              if (session.aborted || latestSelection.current !== selected) return;
              if (eligible.size !== ids.length) {
                toast.error(t("Issue changed in another session"));
                ids = [...eligible];
                setSelected(eligible);
                if (!ids.length) return;
              }
            }
            if (action !== "labels" && bulkChoices(action, ids.map(id => ({ id })), value, finish)) return;
            void executeExplorerBulkAction({
              action, ids, deleteRows,
              value, data: issueData, issuesById: rowIssues, onUpdateIssue,
              onUpdateIssues: (ids, input) => Promise.all(ids.map(id => onUpdateIssue(id, input, rowIssues.get(id)))),
              onDeleteIssues: async (targets, versions) => {
                if (session.aborted) return null;
                if (latestSelection.current !== selected) { toast.error(t("Selection changed. Nothing was deleted.")); return null; }
                return onDeleteIssues(targets, versions);
              },
            }).then(result => { if (result !== null && !session.aborted && submission === latestBulk.current) clearActed(); }, () => {});
          }}
          onClear={() => setSelected(new Set())}
        />
      ) : selected.size > 0 && (
        <div className="project-issues__bulk">
          <span>{selected.size} selected</span>
          <button onClick={() => setSelected(new Set())} type="button">
            Clear
          </button>
          <button
            className="is-danger"
            onClick={() =>
              void deleteIssueSelection(selectedRows, onDeleteIssues).then(result => { if (result !== null) setSelected(new Set()); }, () => {})
            }
            type="button"
          >
            <Trash2 size={13} />
            Delete
          </button>
        </div>
      )}
      <Dialog.Root
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(undefined);
        }}
        open={Boolean(deleteTarget)}
      >
        <Dialog.Portal>
          <Dialog.Overlay data-flow-motion="backdrop" className="project-detail-page__dialog-overlay" />
          <Dialog.Content data-flow-motion="dialog"
            aria-describedby={undefined}
            className="project-detail-page__delete-dialog"
          >
            <Dialog.Title>Delete {deleteTarget?.identifier}?</Dialog.Title>
            <p>This issue will be permanently deleted.</p>
            <footer>
              <Dialog.Close asChild>
                <button type="button">Cancel</button>
              </Dialog.Close>
              <button
                autoFocus
                className="is-danger"
                onClick={() =>
                  deleteTarget &&
                  void onDeleteIssues([deleteTarget.id]).then(() =>
                    setDeleteTarget(undefined),
                  )
                }
                type="button"
              >
                Delete
              </button>
            </footer>
          </Dialog.Content>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
  return issueData ? <IssueRowActionsProvider value={{ data: issueData, onUpdateIssue, onDeleteIssues, onOpenIssue }}>{content}</IssueRowActionsProvider> : content;
}

function displaySnapshot(display: MyIssuesDisplayOptions) {
  return { ...display, properties: [...display.properties] };
}
function filterSnapshot(filter: MyIssuesAppliedFilter): MyIssuesAppliedFilter {
  const values = filterValues(filter);
  return { ...filter, ...values[0], values };
}
function dueDateOptions() {
  return explorerDueDateOptions().slice(0, 3).map(({ id, label }) => ({ id, label, kind: "dueDate" as const }));
}
function uniqueById<T extends { id: string }>(items: T[]) {
  return [...new Map(items.map((item) => [item.id, item])).values()];
}
function toRowData(issue: Issue, issues: Issue[]): MyIssuesRowData {
  return {
    id: issue.id, version: issue.version,
    teamId: issue.team.id,
    cycleId: issue.cycleId,
    identifier: issue.identifier,
    title: issue.title,
    href: `/${location.pathname.split("/")[1]}/issue/${issue.identifier}`,
    priority: issue.priority as 0 | 1 | 2 | 3 | 4,
    state: issue.state,
    labels: issue.labels,
    project: issue.project,
    projectMilestoneId: issue.projectMilestoneId,
    assignee: issue.assignee
      ? {
          id: issue.assignee.id,
          name: issue.assignee.displayName,
          avatarUrl: issue.assignee.avatarUrl,
        }
      : undefined,
    estimate: issue.estimate,
    dueDate: issue.dueDate,
    recurrence: issue.recurrence || undefined,
    createdAt: issue.createdAt,
    updatedAt: issue.updatedAt,
    parentId: issue.parentId,
    ...issueHierarchyFields(issue, issues),
    sortOrder: issue.sortOrder,
  };
}

function ProjectIssuesEmptyState({ onCreateIssue }: { onCreateIssue: () => void }) {
  return (
    <div className="project-issues__intro">
      <ProjectIssuesEmptyMark />
      <ProjectIssuesEmptyMarkPhone />
      <strong>Add issues to the project</strong>
      <p>Start building your project by creating an issue.</p>
      <p><span className="project-issues__intro-note">You can also add teams, team members, and project dates in the project sidebar.</span><span className="project-issues__intro-hint">You can also add teams, team members, and project dates in the project sidebar with <kbd>⌘</kbd><kbd>I</kbd>.</span></p>
      <div>
        <button onClick={onCreateIssue} type="button">
          Create new issue
          <kbd>C</kbd>
        </button>
      </div>
    </div>
  );
}

function ProjectIssuesEmptyMark() {
  return (
    <svg className="project-issues__intro-mark" viewBox="0 0 86 80" fill="none" aria-hidden="true">
      <rect className="project-issues__intro-shadow" x="17.75" y="17.75" width="50.5" height="56.5" rx="7.25" />
      <rect className="project-issues__intro-card" x="17.75" y="11.75" width="50.5" height="56.5" rx="7.25" />
      <circle className="project-issues__intro-line" cx="29" cy="26" r="3.25" />
      <path className="project-issues__intro-line" d="M37 26h20M29 38h28M29 47h22M29 56h14" />
      <circle className="project-issues__intro-orbit" cx="43" cy="40" r="39" />
    </svg>
  );
}

function ProjectIssuesEmptyMarkPhone() {
  return (
    <svg className="project-issues__intro-mark-phone" viewBox="0 0 80 74" fill="none" aria-hidden="true">
      <g className="project-issues__intro-phone-body">
        <path d="M18 33.5c-9.39 0-17-5.96-17-13.3V15h34v5.2c0 7.34-7.61 13.3-17 13.3Z" />
        <path d="M62 33.5c-9.39 0-17-5.96-17-13.3V15h34v5.2c0 7.34-7.61 13.3-17 13.3Z" />
        <path d="M18 73C8.61 73 1 67.04 1 59.7v-5.2h34v5.2C35 67.03 27.39 73 18 73Z" />
        <path d="M62 73c-9.39 0-17-5.96-17-13.3v-5.2h34v5.2C79 67.03 71.39 73 62 73Z" />
      </g>
      <g className="project-issues__intro-phone-opening">
        <ellipse cx="18" cy="13.8" rx="16.2" ry="11.6" />
        <ellipse cx="62" cy="13.8" rx="16.2" ry="11.6" />
        <ellipse cx="18" cy="53.3" rx="16.2" ry="11.6" />
        <ellipse cx="62" cy="53.3" rx="16.2" ry="11.6" />
      </g>
      <g className="project-issues__intro-phone-rim">
        <ellipse cx="18" cy="13.8" rx="17.4" ry="13" />
        <ellipse cx="62" cy="13.8" rx="17.4" ry="13" />
        <ellipse cx="18" cy="53.3" rx="17.4" ry="13" />
        <ellipse cx="62" cy="53.3" rx="17.4" ry="13" />
      </g>
      <path className="project-issues__intro-phone-half" d="M28 53.5c0 3.31-4.48 6-10 6v-12c5.52 0 10 2.69 10 6Z" />
      <g className="project-issues__intro-phone-ring">
        <ellipse cx="18" cy="14" rx="13.5" ry="9.4" strokeDasharray="0.5 3.8" strokeLinecap="round" />
        <ellipse cx="62" cy="14" rx="13.5" ry="9.4" />
        <ellipse cx="18" cy="53.5" rx="13.5" ry="9.4" />
      </g>
      <ellipse className="project-issues__intro-phone-done" cx="62" cy="53.5" rx="13.5" ry="9.4" />
      <path className="project-issues__intro-phone-check" d="m55.5 53.64 3.05 2.39a1 1 0 0 0 1.22.01l8.73-6.54" />
    </svg>
  );
}
