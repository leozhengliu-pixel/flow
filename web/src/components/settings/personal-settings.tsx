import { SettingsRows } from "./settings-rows";
import { ClientStorage } from '@/lib/client-storage'
import { clearTitleRecoveries } from '@/lib/issue-title-recovery'
import { captureWriteScope, currentWorkspaceKey } from '@/lib/api-client'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { useResetOnChange } from "@/hooks/use-reset-on-change";
import { useServerDraft } from "@/hooks/use-server-draft";
import { useDesktopSettings } from '@/hooks/use-desktop-settings';
import { usePhoneLayout } from '@/hooks/use-phone-layout';
import { NotificationChevron, NotificationSlackGlyph } from './notification-glyphs';
import './mobile-notifications.css';
import { ViewGlyph } from '@/components/views/view-icon-picker';
import { UserAvatar } from '@/components/ui/user-avatar';
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { KnownAppIcon } from "@/components/ui/app-logo";
import { useInboxDisplayOptions } from '@/components/inbox/inbox-display-options'
import { PriorityInboxSettings } from '@/components/inbox/hosts'
import { usePriorityInboxRules } from '@/components/inbox/hosts/priority-inbox-settings-metadata'
import {
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  CircleAlert,
  Clipboard,
  Ellipsis,
  Globe,
  KeyRound,
  Mail,
  Pencil,
  MessageCircle,
  Monitor,
  ShieldCheck,
  Smartphone,
} from "lucide-react";
import * as Popover from "@radix-ui/react-popover";
import { toast } from "@/lib/toast";
import { registerSessionCacheClearer } from "@/lib/session-cache-registry";
import { mcpConnectorsEnabled } from "@/lib/mcp-connectors";
import { NotificationChannelSettings } from './notification-channel-settings';
import { PersonalConnectorSettings } from './personal-connectors';
import { toCredentialCreationOptions, serializeCreationCredential } from '@/lib/webauthn';
import { roleSatisfiesSecurityPermission } from '@/lib/security-setting'
import { ReviewCode } from '@/components/reviews/review-code';
import { MATCH_INTERFACE_CODE_THEME } from '@/components/reviews/review-code-theme';
import { NavLink } from "react-router-dom";

import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import {
  deletePushSubscription,
  addCommitSigningKey,
  beginPasskeyRegistration,
  createAPIKey,
  deleteAccount,
  deletePasskey,
  fetchAccountIdentities,
  fetchAuthProviders,
  fetchAccountSessions,
  fetchCommitSigningKey,
  fetchPasskeys,
  fetchPersonalDataExports,
  requestPersonalDataExport,
  type PersonalDataExport,
  finishPasskeyRegistration,
  listPushSubscriptions,
  logoutAccount,
  removeMember,
  removeCommitSigningKey,
  revokeAccountSession,
  revokeAPIKey,
  revokeOtherAccountSessions,
  revokeOAuthAuthorization,
  updateAccountProfile,
  updateAPIKey,
  updateNotificationPreferences,
  unlinkAccountIdentity,
  updatePasskey,
} from "@/lib/api";
import { ApiError } from "@/lib/api-client";
import type { NotificationSettingsView, SettingsPageId } from "@/lib/app-routes";
import { settingsPath } from "@/lib/app-routes";
import type {
  APIKey,
  AccountSessionInfo,
  BootstrapData,
  CommitSigningKey,
  NotificationPreferences,
  OAuthAuthorization,
  Passkey,
} from "@/types/flow";
import { useI18n } from "@/i18n/i18n";
import { translateToChinese } from "@/i18n/translate";
import { resolveFirstDay } from "@/lib/runtime-preferences";
import { TeamIcon } from "@/components/issue/issue-icons";
import { GridLoader } from '@/components/ui/grid-loader'
import {
  SettingsPageTitle,
  UnsavedSettings,
  SettingsRow,
  SettingsGroup,
  SettingsSection,
  SettingsSelect,
  SettingsToggle,
  type SettingsSelectOption,
} from "./settings-primitives";

import { CodeHostConnectionRows, ConnectAction } from "./code-host-accounts";
import { PersonalConnectionRows } from "./personal-connection-rows";
import { ChatConnectionRows } from "./chat-connection-rows";
import { IntegrationBrandIcon } from "./integration-brand-icon";
import { useChatPlatform } from "@/lib/chat-platform";
import { useChatIntegrationSettings } from "./chat-binding-support";
import { CHAT_PERSONAL_STATE_COPY, chatChannelPreferences, chatPersonalState } from "./chat-personal-notifications";

import "./personal-settings.css";
import "./mobile-profile.css";
import { EXPLICIT_SYSTEM_THEME } from "@/lib/theme";
import {
  applyThemeTransfer,
  buildThemeTransferPayload,
  parseThemeTransfer,
  serializeThemeTransfer,
} from "@/lib/theme-transfer";
import { AgentSkillsList } from './agent-skills-list'

export type PersonalSettingsValues = Record<string, string | boolean>;

type Props = {
  page: SettingsPageId;
  notificationChannel?: NotificationSettingsView;
  onNavigateNotification?: (channel?: NotificationSettingsView) => void;
  apiKeyMode?: "new" | "detail" | "edit";
  apiKeyId?: string;
  signingKeyMode?: "new";
  data: BootstrapData;
  values: PersonalSettingsValues;
  setValue: (key: string, value: string | boolean) => void;
  onNavigate: (page: SettingsPageId) => void;
  onCreateAPIKey?: () => void;
  onCreateSigningKey?: () => void;
  onOpenAPIKey?: (key: APIKey) => void;
  onEditAPIKey?: (key: APIKey) => void;
  onLogout?: () => Promise<void>;
  onReload: () => Promise<void>;
  onBack: () => void;
  onCustomizeSidebar: () => void;
  onOpenCodingTools?: () => void;
};

type PersonalTranslate = (source: string) => string;

// Keeps the one-time secret available during the create -> detail navigation
// even when a browser blocks sessionStorage. It is deleted as soon as the
// detail page consumes it and is never sent back to the API.
const pendingAPIKeySecrets = new Map<string, string>();
// A secret nobody opened (the detail page never mounted) must not outlive the viewer: the next one in this tab could read it.
registerSessionCacheClearer(() => pendingAPIKeySecrets.clear());

// Personal settings are kept local until the shared catalog owns every key.
// This avoids falling back to partially translated legacy DOM mutations.
const PERSONAL_ZH: Record<string, string> = {
  Preferences: "偏好设置",
  Profile: "个人资料",
  Notifications: "通知",
  "Code & reviews": "代码与评审",
  "Security & access": "安全与访问",
  "Connected accounts": "已连接账户",
  "Agent personalization": "Agent 个性化",
  General: "通用",
  "Interface and theme": "界面与主题",
  "Desktop application": "桌面应用",
  "Automations and workflows": "自动化与工作流",
  Language: "语言",
  "Choose the language used throughout the application":
    "选择整个应用使用的语言",
  "Default home view": "默认主页视图",
  "Select which view to display when launching Flow":
    "选择启动 Flow 时显示的视图",
  "Flow Agent (default)": "Flow Agent（默认）",
  Inbox: "收件箱",
  "My issues": "我的事项",
  "Display names": "显示名称",
  "Select how names are displayed in the Flow interface":
    "选择名称在 Flow 界面中的显示方式",
  "Full name": "全名",
  "First name": "名字",
  Username: "用户名",
  username: "用户名",
  "One word, like a nickname or first name": "一个单词，例如昵称或名字",
  "First day of the week": "每周第一天",
  "Used for date pickers": "用于日期选择器",
  Monday: "星期一",
  Saturday: "星期六",
  Sunday: "星期日",
  "Convert text emoticons into emojis": "将文本表情转换为 Emoji",
  "Strings like :) will be converted to 🙂": "类似 :) 的文本会转换为 🙂",
  "Send comments on…": "提交评论快捷键…",
  "Choose which key press is used to submit comments":
    "选择提交评论所使用的按键",
  "App sidebar": "应用侧边栏",
  "Customize sidebar item visibility, ordering, and badge style":
    "自定义侧边栏项目的可见性、顺序和徽标样式",
  Customize: "自定义",
  "Font size": "字体大小",
  "Adjust the size of text across the app": "调整整个应用的文字大小",
  Small: "小",
  Default: "默认",
  Large: "大",
  "Use pointer cursors": "使用指针光标",
  "Change the cursor to a pointer when hovering over any interactive elements":
    "悬停在任何交互元素上时使用指针光标",
  "Underline links": "为链接添加下划线",
  "Always underline links in text content": "始终为正文中的链接添加下划线",
  "Disable animated images & emoji": "停用动画图片和 Emoji",
  "When enabled, GIFs and animated emojis remain static until hovered":
    "启用后，GIF 和动态 Emoji 在悬停前保持静止",
  "When enabled, GIFs and animated emojis will be static by default and animate only on hover.":
    "启用后，GIF 和动态 Emoji 默认保持静止，仅在悬停时播放动画。",
  "Interface theme": "界面主题",
  "Light theme": "浅色主题",
  "Theme to use for light system appearance": "系统为浅色外观时使用的主题",
  "Theme to use for dark system appearance": "系统为深色外观时使用的主题",
  "Dark theme": "深色主题",
  "Light high contrast": "浅色高对比",
  "Dark high contrast": "深色高对比",
  "Choose the light appearance variant": "选择浅色外观变体",
  "Choose the dark appearance variant": "选择深色外观变体",
  "Could not import theme preferences": "无法导入主题偏好",
  "Theme preferences imported": "主题偏好已导入",
  "Could not copy theme preferences": "无法复制主题偏好",
  "Theme preferences copied": "主题偏好已复制",
  "Copy or import interface and code theme preferences as JSON": "以 JSON 复制或导入界面与代码主题偏好",
  "Import theme": "导入主题",
  "Export theme": "导出主题",
  "Select or customize your interface color scheme": "选择或自定义界面配色方案",
  "System preference": "跟随系统",
  Light: "浅色",
  Dark: "深色",
  "Open in desktop app": "在桌面应用中打开",
  "Automatically open links in desktop app when possible":
    "尽可能自动在桌面应用中打开链接",
  "Auto-assign to self": "自动指派给自己",
  "When creating new issues, always assign them to yourself by default":
    "创建新事项时默认指派给自己",
  "On move to started status, assign to yourself":
    "移至“已开始”状态时指派给自己",
  "When you move an unassigned issue to started, it will be automatically assigned to you":
    "将未指派事项移至已开始状态时，自动指派给自己",
  "Profile picture": "头像",
  Email: "邮箱",
  Title: "职位",
  "Your job title or role": "你的职位或角色",
  "Software engineer": "软件工程师",
  Cancel: "取消",
  "Security settings": "安全设置",
  Breadcrumb: "面包屑导航",
  Create: "创建",
  Update: "更新",
  "Saving…": "正在保存…",
  "Profile updated": "个人资料已更新",
  "Could not update profile": "无法更新个人资料",
  "Workspace access": "工作区访问权限",
  "Remove yourself from workspace": "将自己移出工作区",
  "Leave workspace": "离开工作区",
  "Change email": "更改邮箱",
  "You will lose access to this workspace. An administrator must invite you again to restore access.":
    "你将失去此工作区的访问权限。管理员需要重新邀请你才能恢复访问。",
  "Could not leave workspace": "无法离开工作区",
  "Push notifications": "推送通知",
  "Choose which notifications are pushed to your devices. All notifications will still appear in your inbox.":
    "选择要推送到设备的通知。所有通知仍会显示在收件箱中。",
  Desktop: "桌面端",
  Mobile: "移动端",
  Enabled: "已启用",
  Disabled: "已停用",
  "Not available in Flow web": "Flow 网页版暂不可用",
  "Enabled for all notifications": "已为所有通知启用",
  "Not connected": "未连接",
  "Updates from Flow": "Flow 更新",
  "Changelog": "更新日志",
  "Manage how notifications are organized in your inbox": "管理通知在收件箱中的组织方式",
  "Separate important notifications from the rest of your inbox": "将重要通知与收件箱中的其他通知分开",
  "Priority notifications": "优先通知",
  "Choose which notifications are treated as priority": "选择哪些通知被视为优先",
  "types": "种类型",
  "Subscribe to product announcements and important changes from the Flow team":
    "订阅 Flow 团队的产品公告和重要变更",
  "Show updates in sidebar": "在侧边栏显示更新",
  "Highlight new features and improvements in the app sidebar":
    "在应用侧边栏突出显示新功能和改进",
  "Changelog newsletter": "更新日志简报",
  "Receive an email twice a month highlighting new features and improvements":
    "每月接收两封介绍新功能和改进的邮件",
  Marketing: "营销",
  "Marketing and onboarding": "营销与引导",
  "Occasional updates to help you get the most out of Flow":
    "偶尔发送帮助你更好使用 Flow 的更新",
  "Other updates": "其他更新",
  "Invite accepted": "邀请已接受",
  "Email when invitees accept an invite": "受邀者接受邀请时发送邮件",
  "Privacy and legal updates": "隐私与法律更新",
  "Email when privacy policies or terms of service change":
    "隐私政策或服务条款变更时发送邮件",
  "Data processing agreement (DPA)": "数据处理协议（DPA）",
  "Data processing agreement": "数据处理协议",
  "Email when our DPA changes": "DPA 变更时发送邮件",
  "Email notifications": "邮件通知",
  "Desktop notifications": "桌面通知",
  "Applies across your browsers with notifications enabled": "适用于所有已启用通知的浏览器",
  "Notifications delivered to your email address": "发送至你的邮箱的通知",
  "General notifications": "通用通知",
  "Feature notifications": "功能通知",
  "Assignments, unassignments, and membership changes": "指派、取消指派和成员变更",
  "Changes to status, priority, and blocking relationships": "状态、优先级和阻塞关系变更",
  "Comments, replies, and thread resolutions": "评论、回复和讨论解决状态",
  "Mentions in comments or content": "评论或正文中的提及",
  "Emoji reactions to your content": "对你发布内容的表情回应",
  "Activity on resources you subscribe to": "你订阅的资源动态",
  "Changes to document content and subscriptions": "文档内容和订阅变更",
  "Project and initiative updates": "项目和目标更新",
  "Reminders, due dates, and SLA updates": "提醒、截止日期和 SLA 更新",
  "Messages and failures from loops": "Loops 的消息和运行失败通知",
  "OAuth apps and integrations": "OAuth 应用和集成",
  "Requests from your customers": "来自客户的需求",
  "Issues added to triage": "进入分流的事项",
  "Browser notification permission": "浏览器通知权限",
  "Enable browser notifications": "启用浏览器通知",
  "Email delivery": "邮件投递方式",
  "Immediately": "立即发送",
  "Digest": "摘要",
  "Send urgent notifications immediately": "立即发送紧急通知",
  "Devices": "设备",
  "Enable email notifications": "启用邮件通知",
  "Enable desktop notifications": "启用桌面通知",
  "Notification sounds": "通知声音",
  "Web browser": "网页浏览器",
  Remove: "移除",
  "No browser push devices": "没有浏览器推送设备",
  "Browser devices appear here after notification permission is granted.":
    "授予通知权限后，浏览器设备会显示在这里。",
  "Could not save notifications": "无法保存通知设置",
  "Could not remove device": "无法移除设备",
  "Review GitHub pull requests and agent code diffs in Flow":
    "在 Flow 中评审 GitHub 拉取请求和 Agent 代码差异",
  "Enable code reviews": "启用代码评审",
  "Review GitHub pull requests, accessible from the sidebar":
    "从侧边栏评审 GitHub 拉取请求",
  "Auto-convert draft pull requests": "自动转换草稿拉取请求",
  "Automatically mark your drafts as ready upon approval or requesting a review":
    "批准或请求评审时，自动将草稿标记为可评审",
  "Merge strategy": "合并策略",
  "Choose the default merge strategy for pull requests":
    "选择拉取请求的默认合并策略",
  "Squash and merge": "压缩并合并",
  "Merge commit": "创建合并提交",
  "Rebase and merge": "变基并合并",
  "Code theme": "代码主题",
  "Match interface theme": "跟随界面主题",
  "Syntax highlighting theme used in code diffs": "代码差异中使用的语法高亮主题",
  "Matches your interface theme unless overridden": "默认跟随界面主题，可单独覆盖",
  "Select the syntax highlighting theme used in code diffs and viewers":
    "选择代码差异和查看器使用的语法高亮主题",
  "Flow Light": "Flow 浅色",
  "Flow Dark": "Flow 深色",
  "GitHub Light": "GitHub 浅色",
  "GitHub Dark": "GitHub 深色",
  Font: "字体",
  "Code font": "代码字体",
  Regular: "常规",
  "12px, Regular, Default": "12px，常规，默认",
  "13px, Regular, Default": "13px，常规，默认",
  "14px, Regular, Default": "14px，常规，默认",
  "Choose which review activity appears in your Flow inbox and push notifications":
    "选择要显示在 Flow 收件箱和推送通知中的评审活动",
  "Comments & reviews": "评论与评审",
  "Comments, mentions, and submitted reviews": "评论、提及和已提交的评审",
  All: "全部",
  "Exclude Bots": "排除机器人",
  "Mentions only": "仅提及",
  "Review requests": "评审请求",
  "Requests for your personal review": "请求你个人评审",
  "GitHub team review requests": "GitHub 团队评审请求",
  "Requests for review from your GitHub teams with 10 or fewer members":
    "来自成员不超过 10 人的 GitHub 团队的评审请求",
  "Checks & merge queue": "检查与合并队列",
  "Check failures and merge queue updates": "检查失败和合并队列更新",
  "Signed commits": "签名提交",
  "Require signed commits": "要求签名提交",
  "Users must upload a signing key before starting a coding session":
    "用户必须先上传签名密钥才能开始编码会话",
  "No signing key added": "尚未添加签名密钥",
  "Add key": "添加密钥",
  "External tools": "外部工具",
  "Configure coding tools": "配置编码工具",
  "Configure the external coding tools you can open issues in":
    "配置可用于打开事项的外部编码工具",
  "Git attachment format": "Git 附件格式",
  "The format of GitHub/GitLab attachments on issues":
    "事项中 GitHub/GitLab 附件的格式",
  "Issue title": "标题",
  "Title and URL": "标题和 URL",
  "On git branch copy, move issue to started status":
    "复制 Git 分支时将事项移至已开始状态",
  "After copying the git branch name, issue status is moved to the team’s first started workflow status.":
    "复制 Git 分支名称后，将事项状态移至团队的第一个已开始工作流状态。",
  "On open in coding tool, move issue to started status":
    "在编码工具中打开时将事项移至已开始状态",
  "After opening an issue in a coding tool or copying as prompt, issue status is moved to the team’s first started workflow status.":
    "在编码工具中打开事项或复制为提示词后，将事项状态移至团队的第一个已开始工作流状态。",
  Sessions: "会话",
  "Devices logged into your account": "已登录你账户的设备",
  "No sessions": "没有会话",
  "Current session": "当前会话",
  "Log out": "退出登录",
  "Signed-in session": "已登录会话",
  "Last active": "上次活动时间",
  expires: "到期时间",
  teams: "个团队",
  "other session": "个其他会话",
  "other sessions": "个其他会话",
  "Revoke all": "全部撤销",
  Revoke: "撤销",
  Passkeys: "通行密钥",
  "Passkeys are a secure way to sign in to your Flow account":
    "通行密钥是一种安全登录 Flow 账户的方式",
  "No passkeys registered": "尚未注册通行密钥",
  "Passkey enrollment is not available on this server.":
    "此服务器暂不支持注册通行密钥。",
  "Passkey enrollment is not available on this browser.":
    "当前浏览器暂不支持注册通行密钥。",
  "Passkeys require a secure connection": "通行密钥需要安全连接。",
  "Passkeys are unavailable on IP addresses; use localhost or HTTPS":
    "IP 地址无法使用通行密钥，请改用 localhost 或 HTTPS。",
  "Passkey registration was canceled": "通行密钥注册已取消",
  "Passkey added": "通行密钥已添加",
  "Unable to add passkey": "无法添加通行密钥",
  "Passkey name": "通行密钥名称",
  "Never used": "从未使用",
  Rename: "重命名",
  "Could not rename passkey": "无法重命名通行密钥",
  "Press Enter to save or Escape to cancel":
    "按 Enter 保存，按 Escape 取消",
  "Revoke passkey?": "撤销通行密钥？",
  "This passkey will no longer be able to sign in to Flow.":
    "此通行密钥将无法再登录 Flow。",
  "Unable to revoke passkey": "无法撤销通行密钥",
  "Personal API keys": "个人 API 密钥",
  "Use Flow’s API to build your own integrations":
    "使用 Flow API 构建自己的集成",
  "No API keys created": "尚未创建 API 密钥",
  "Key name": "密钥名称",
  "A descriptive name for this API key…": "为此 API 密钥填写描述性名称…",
  "Key name is required": "请输入密钥名称",
  "Key name must be at least 2 characters": "密钥名称至少需要 2 个字符",
  "An API key with this name already exists": "已存在同名 API 密钥",
  "Create API key": "创建 API 密钥",
  "API key created": "API 密钥已创建",
  "API key": "API 密钥",
  "When using the API key all actions are attributed to you as an individual":
    "使用 API 密钥时，所有操作都会归属于你个人",
  "Only enable the minimum permissions required for your use case":
    "仅启用用例所需的最低权限",
  Permissions: "权限",
  "Full access": "完全访问",
  "No permissions": "无权限",
  "Only select permissions…": "仅选择权限…",
  Read: "读取",
  "Read all workspace data available to you": "读取你可访问的全部工作区数据",
  Write: "写入",
  "Read and write all workspace data available to you":
    "读取和写入你可访问的全部工作区数据",
  "Create issues": "创建事项",
  "Create and update issues": "创建和更新事项",
  "Create comments": "创建评论",
  "Create issue comments": "创建事项评论",
  Admin: "管理员",
  "Access admin-only API features": "访问仅限管理员的 API 功能",
  "Team access": "团队访问权限",
  "Set limits around which teams can be accessed via this API key":
    "限制此 API 密钥可访问的团队",
  "All teams you have access to": "你有权访问的所有团队",
  Teams: "团队",
  "Only select teams…": "仅选择团队…",
  "Select teams…": "选择团队…",
  "Remove team": "移除团队",
  "No teams found": "未找到团队",
  "No teams selected": "未选择团队",
  "Toggle menu": "切换菜单",
  "Copy this key now. It will not be shown again.":
    "请立即复制此密钥，关闭后将不再显示。",
  "This secret is shown once. Store it somewhere safe before leaving this page.":
    "此密钥只显示一次，请在离开页面前将其保存到安全位置。",
  "This secret is shown once. Copy it before closing.":
    "此密钥只显示一次，请在关闭前复制。",
  "This API key will not be visible in the future. Please copy it now.":
    "此 API 密钥之后将不再显示，请立即复制。",
  "Copy to clipboard": "复制到剪贴板",
  Copy: "复制",
  Copied: "已复制",
  Done: "完成",
  "Could not copy API key": "无法复制 API 密钥",
  "Personal API key copied to clipboard": "个人 API 密钥已复制到剪贴板",
  "Select at least one permission": "至少选择一项权限",
  "Select at least one team": "至少选择一个团队",
  "Could not create API key": "无法创建 API 密钥",
  Created: "创建于",
  Edit: "编辑",
  Save: "保存",
  "Edit API key": "编辑 API 密钥",
  "Revoke API key": "撤销 API 密钥",
  "Open menu": "打开菜单",
  "API key menu": "API 密钥菜单",
  "API key updated": "API 密钥已更新",
  "Could not update API key": "无法更新 API 密钥",
  "API key revoked": "API 密钥已撤销",
  "active API key": "个有效 API 密钥",
  "Manage API keys": "管理 API 密钥",
  "New API key": "新建 API 密钥",
  "New passkey": "新建通行密钥",
  Rotate: "轮换",
  "Could not rotate API key": "无法轮换 API 密钥",
  "Could not revoke API key": "无法撤销 API 密钥",
  "Revoke API key?": "撤销 API 密钥？",
  "Applications using this key will no longer access Flow data.":
    "使用此密钥的应用将无法再访问 Flow 数据。",
  "Last used": "上次使用",
  "Commit signing key": "提交签名密钥",
  "Coding sessions use this key to sign your commits":
    "编码会话使用此密钥为提交签名",
  "Add commit signing key": "添加提交签名密钥",
  "Paste an unencrypted SSH or PGP private key. The private material is validated and never stored.":
    "粘贴未加密的 SSH 或 PGP 私钥。私钥只会被验证，不会被保存。",
  "Private key": "私钥",
  "Private key is required": "请输入私钥",
  "A descriptive name for this key…": "为此密钥填写描述性名称…",
  "Paste your private key here…": "在此粘贴私钥…",
  "Paste an unencrypted SSH or GPG private key or drop a key file here":
    "粘贴未加密的 SSH 或 GPG 私钥，或将密钥文件拖到这里",
  "You can also drop a key file here": "也可以将密钥文件拖到这里",
  "Upload key": "上传密钥",
  "Signing key uploaded": "签名密钥已上传",
  "Signing key removed": "签名密钥已移除",
  "Unable to upload signing key": "无法上传签名密钥",
  "Unable to remove signing key": "无法移除签名密钥",
  "Unable to read signing key": "无法读取签名密钥",
  "Upload this key again so coding sessions can sign your commits":
    "请重新上传此密钥，以便编码会话为你的提交签名",
  "Upload again": "重新上传",
  "Authorized applications": "已授权应用",
  "OAuth applications you’ve approved": "你已授权的 OAuth 应用",
  "No authorized applications": "没有已授权应用",
  "Revoke authorized application?": "撤销已授权应用？",
  "This application will no longer access your Flow account.":
    "此应用将无法再访问你的 Flow 账户。",
  "Could not revoke authorized application": "无法撤销已授权应用",
  "Revoke all other sessions?": "撤销所有其他会话？",
  "Every other device will need to sign in again.":
    "所有其他设备都需要重新登录。",
  "Could not load security information": "无法加载安全信息",
  "Other sessions revoked": "已撤销其他会话",
  "Could not revoke sessions": "无法撤销会话",
  "Show all": "显示全部",
  "Show less": "收起",
  "Session revoked": "会话已撤销",
  "Revoke access": "撤销访问权限",
  "Log out?": "退出登录？",
  "You will be logged out from this session": "你将从此会话退出登录",
  "This device will no longer be able to access your account":
    "此设备将无法再访问你的账户",
  Device: "设备",
  "IP address": "IP 地址",
  "Last location": "上次位置",
  "Original sign in": "首次登录",
  Unknown: "未知",
  "API key not found": "未找到 API 密钥",
  "This API key may have been revoked or removed":
    "此 API 密钥可能已被撤销或移除",
  "Connect your user accounts to sync attribution of your actions between apps":
    "连接用户账户，以同步你在不同应用中的操作归属",
  "Sync your message attribution, and receive notifications in Slack":
    "同步消息归属并在 Slack 中接收通知",
  "Sync your calendar out-of-office status to Flow":
    "将日历中的外出状态同步到 Flow",
  "Preview issues, projects, and views within Notion":
    "在 Notion 中预览事项、项目和视图",
  "Review code in Flow and sync attribution of your git-related actions":
    "在 Flow 中评审代码并同步 Git 相关操作的归属",
  Connected: "已连接",
  Connect: "连接",
  "Sign-in identities": "登录身份",
  "Identity provider accounts connected to your Flow profile":
    "连接到 Flow 个人资料的身份提供商账户",
  "last used": "上次使用时间",
  Unlink: "解除关联",
  "No sign-in identities connected": "未连接登录身份",
  "Could not load connected accounts": "无法加载已连接账户",
  "Could not unlink identity": "无法解除身份关联",
  "Your personal settings for Flow Agent": "Flow Agent 的个人设置",
  Guidance: "指引",
  "Provide personal instructions and context for Flow Agent when responding to conversations":
    "为 Flow Agent 回复会话时提供个人指引和上下文",
  "AI prompt rules": "AI 提示规则",
  "Enter personal guidance for Flow Agent (optional)…":
    "输入 Flow Agent 的个人指引（可选）…",
  Skills: "技能",
  "Reusable prompts auto-selected by the agent or invoked via slash commands":
    "由 Agent 自动选择或通过斜杠命令调用的可复用提示",
  "Create skill": "创建技能",
  "No skills created": "尚未创建技能",
  "MCP connectors": "MCP 连接器",
  "Add MCP connectors for use with Flow Agent. Workspace admins can manage available connectors in security settings.":
    "添加供 Flow Agent 使用的 MCP 连接器。工作区管理员可在安全设置中管理可用连接器。",
  "Agent MCP access disabled in this workspace":
    "此工作区已停用 Agent MCP 访问",
  Configure: "配置",
  "?": "？",
};

export function PersonalSettings(props: Props) {
  const { locale } = useI18n();
  const p = useCallback<PersonalTranslate>(
    (source) => (locale === "zh-CN" ? (PERSONAL_ZH[source] ?? translateToChinese(source)) : source),
    [locale],
  );
  // Leaving the settings view drops a hand-off secret that was never shown.
  useEffect(() => () => pendingAPIKeySecrets.clear(), []);
  let content: ReactNode;
  if (props.page === "preferences") content = <Preferences {...props} p={p} />;
  else if (props.page === "profile") content = <Profile {...props} p={p} />;
  else if (props.page === "notifications")
    content = <Notifications {...props} p={p} />;
  else if (props.page === "code-and-reviews")
    content = <CodeReviews {...props} p={p} />;
  else if (props.page === "account-security")
    content = <Security {...props} p={p} />;
  else if (props.page === "connections")
    content = <Connections {...props} p={p} />;
  else content = <Agents {...props} p={p} />;
  return <div className={`personal-settings${props.page === "notifications" && !props.notificationChannel ? " personal-notifications-overview" : ""}`}>{content}</div>;
}

type PersonalProps = Props & { p: PersonalTranslate };

function PersonalPageTitle({
  children,
  description,
}: {
  children: ReactNode;
  description?: ReactNode;
}) {
  return (
    <SettingsPageTitle
      className="personal-page-header"
      description={description}
    >
      {children}
    </SettingsPageTitle>
  );
}
function PersonalSection({
  action,
  className,
  headerClassName,
  id,
  title,
  description,
  children,
  grouped,
}: {
  action?: ReactNode;
  className?: string;
  headerClassName?: string;
  id?: string;
  title?: string;
  description?: string;
  children: ReactNode;
  grouped?: boolean;
}) {
  return (
    <SettingsSection
      grouped={grouped}
      action={action}
      className={`personal-section${className ? ` ${className}` : ""}`}
      description={description}
      id={id}
      headerClassName={headerClassName}
      title={title}
    >
      {children}
    </SettingsSection>
  );
}
function PersonalRow(props: React.ComponentProps<typeof SettingsRow>) {
  return <SettingsRow {...props} />;
}
function PersonalSelect({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: string;
  options: SettingsSelectOption[];
  onChange: (value: string) => void;
}) {
  return (
    <SettingsSelect
      entityName={isBusinessName}
      label={label}
      onChange={onChange}
      options={options}
      value={value}
    />
  );
}
function Action({
  children,
  onClick,
  danger,
  primary,
  disabled,
  label,
  title,
}: {
  children: ReactNode;
  onClick?: () => void;
  danger?: boolean;
  primary?: boolean;
  disabled?: boolean;
  label?: string;
  title?: string;
}) {
  return (
    <button
      aria-label={label}
      title={title}
      disabled={disabled}
      className={`personal-action${danger ? " danger" : ""}${primary ? " primary" : ""}`}
      onClick={onClick}
    >
      {children}
    </button>
  );
}

function Preferences({
  values,
  setValue,
  p,
  onCustomizeSidebar,
}: PersonalProps) {
  const { locale, setLocale, t } = useI18n();
  const desktop = useDesktopSettings();
  const interfaceTheme = values.interfaceTheme === EXPLICIT_SYSTEM_THEME ? "System preference" : String(values.interfaceTheme);
  const chooseTheme = (value: string) =>
    setValue("interfaceTheme", value === "System preference" ? EXPLICIT_SYSTEM_THEME : value);
  const emoticonDescription = p("Strings like :) will be converted to 🙂");
  return (
    <>
      <PersonalPageTitle>{p("Preferences")}</PersonalPageTitle>
      <PersonalSection title={p("General")}>
        <PersonalRow
          title={p("Default home view")}
          description={p("Select which view to display when launching Flow")}
        >
          <PersonalSelect
            label={p("Default home view")}
            value={String(values.homeView)}
            options={localizedOptionsWithNote(p, [
              "Flow Agent (default)",
              "Inbox",
              "My issues",
            ])}
            onChange={(v) => setValue("homeView", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Display names")}
          description={p(
            "Select how names are displayed in the Flow interface",
          )}
        >
          <PersonalSelect
            label={p("Display names")}
            value={String(values.displayNames)}
            options={localizedOptions(p, [
              "Full name",
              "First name",
              "Username",
            ])}
            onChange={(v) => setValue("displayNames", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("First day of the week")}
          description={p("Used for date pickers")}
        >
          <PersonalSelect
            label={p("First day of the week")}
            value={resolveFirstDay(values.firstDay ? String(values.firstDay) : undefined, locale)}
            options={localizedOptions(p, ["Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"])}
            onChange={(v) => setValue("firstDay", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Convert text emoticons into emojis")}
          description={
            <>
              {emoticonDescription.replace(/\s*🙂\s*$/, "")}
              {" "}
              <span className="personal-emoticon-emoji">🙂</span>
            </>
          }
        >
          <SettingsToggle
            label={p("Convert text emoticons into emojis")}
            checked={Boolean(values.emoticons)}
            onChange={(v) => setValue("emoticons", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Send comments on…")}
          description={p("Choose which key press is used to submit comments")}
        >
          <PersonalSelect
            label={p("Send comments on…")}
            value={String(values.sendComments)}
            options={localizedOptions(p, ["Enter", "⌘ Enter"])}
            onChange={(v) => setValue("sendComments", v)}
          />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection title={p("Interface and theme")}>
        <PersonalRow
          title={p("App sidebar")}
          description={p(
            "Customize sidebar item visibility, ordering, and badge style",
          )}
        >
          <Action label={desktop ? t('Customize sidebar') : undefined} onClick={onCustomizeSidebar}>{p("Customize")}</Action>
        </PersonalRow>
        <PersonalRow
          title={p("Font size")}
          description={p("Adjust the size of text across the app")}
        >
          <PersonalSelect
            label={p("Font size")}
            value={String(values.fontSize)}
            options={localizedOptions(p, ["Small", "Default", "Large"])}
            onChange={(v) => setValue("fontSize", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Use pointer cursors")}
          description={p(
            "Change the cursor to a pointer when hovering over any interactive elements",
          )}
        >
          <SettingsToggle
            label={p("Use pointer cursors")}
            checked={Boolean(values.pointerCursor)}
            onChange={(v) => setValue("pointerCursor", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Underline links")}
          description={p("Always underline links in text content")}
        >
          <SettingsToggle
            label={p("Underline links")}
            checked={Boolean(values.underlineLinks)}
            onChange={(v) => setValue("underlineLinks", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Disable animated images & emoji")}
          description={p(
            desktop
              ? "When enabled, GIFs and animated emojis remain static until hovered"
              : "When enabled, GIFs and animated emojis will be static by default and animate only on hover.",
          )}
        >
          <SettingsToggle
            label={p("Disable animated images & emoji")}
            checked={Boolean(values.disableAnimatedImages)}
            onChange={(v) => setValue("disableAnimatedImages", v)}
          />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection>
        <PersonalRow
          title={p("Interface theme")}
          description={p("Select or customize your interface color scheme")}
        >
          <PersonalSelect
            label={p("Interface theme")}
            value={interfaceTheme}
            options={localizedOptions(p, [
              "System preference",
              "Light",
              "Dark",
            ])}
            onChange={chooseTheme}
          />
        </PersonalRow>
        {interfaceTheme === "System preference" && <PersonalRow
          title={p("Light")}
          description={p("Theme to use for light system appearance")}
        >
          <PersonalSelect
            label={p("Light theme")}
            value={String(values.lightTheme || "Light")}
            options={localizedOptions(p, [
              "Light",
              "Light high contrast",
            ])}
            onChange={(v) => setValue("lightTheme", v)}
          />
        </PersonalRow>}
        {interfaceTheme === "System preference" && <PersonalRow
          title={p("Dark")}
          description={p("Theme to use for dark system appearance")}
        >
          <PersonalSelect
            label={p("Dark theme")}
            value={String(values.darkTheme || "Dark")}
            options={localizedOptions(p, [
              "Dark",
              "Dark high contrast",
            ])}
            onChange={(v) => setValue("darkTheme", v)}
          />
        </PersonalRow>}
        <PersonalRow
          title={p("Export theme")}
          description={p("Copy or import interface and code theme preferences as JSON")}
        >
          <div className="personal-theme-transfer">
            <Action
              onClick={() => {
                const payload = buildThemeTransferPayload({
                  interfaceTheme,
                  codeTheme: String(values.codeTheme ?? ""),
                  codeFont: String(values.codeFont ?? ""),
                  fontSize: String(values.fontSize ?? ""),
                });
                void navigator.clipboard
                  .writeText(serializeThemeTransfer(payload))
                  .then(() => toast.success(p("Theme preferences copied")))
                  .catch(() => toast.error(p("Could not copy theme preferences")));
              }}
            >
              {p("Export theme")}
            </Action>
            <Action
              onClick={() => {
                const raw = window.prompt(p("Import theme"));
                if (!raw) return;
                try {
                  const next = applyThemeTransfer(parseThemeTransfer(raw));
                  if (next.interfaceTheme) chooseTheme(next.interfaceTheme);
                  if (next.codeTheme) setValue("codeTheme", next.codeTheme);
                  if (next.codeFont) setValue("codeFont", next.codeFont);
                  if (next.fontSize) setValue("fontSize", next.fontSize);
                  toast.success(p("Theme preferences imported"));
                } catch {
                  toast.error(p("Could not import theme preferences"));
                }
              }}
            >
              {p("Import theme")}
            </Action>
          </div>
        </PersonalRow>
      </PersonalSection>
      <PersonalSection>
        <PersonalRow
          title={p("Code theme")}
          description={p("Matches your interface theme unless overridden")}
        >
          <CodeThemeSelect value={String(values.codeTheme)} p={p} onChange={(v) => setValue("codeTheme", v)} />
        </PersonalRow>
        <PersonalRow title={p("Font")}>
          <PersonalSelect
            label={p("Code font")}
            value={String(values.codeFont)}
            options={localizedOptions(p, [
              "12px, Regular, Default",
              "13px, Regular, Default",
              "14px, Regular, Default",
            ])}
            onChange={(v) => setValue("codeFont", v)}
          />
        </PersonalRow>
        <pre className="personal-code-preview" data-i18n-ignore>
          <ReviewCode path="preview.ts" theme={values.codeTheme ? String(values.codeTheme) : undefined} font={String(values.codeFont)} content={'const config = {\n  apiUrl: "https://api.example.com",\n  timeout: 5000,\n  debug: true\n};'}/>
        </pre>
      </PersonalSection>
      <PersonalSection title={p("Desktop application")}>
        <PersonalRow
          title={p("Open in desktop app")}
          description={p(
            "Automatically open links in desktop app when possible",
          )}
        >
          <SettingsToggle
            label={p("Open in desktop app")}
            checked={Boolean(values.desktopLinks)}
            onChange={(v) => setValue("desktopLinks", v)}
          />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection title={p("Automations and workflows")}>
        <PersonalRow
          title={p("Auto-assign to self")}
          description={p(
            "When creating new issues, always assign them to yourself by default",
          )}
        >
          <SettingsToggle
            label={p("Auto-assign to self")}
            checked={Boolean(values.autoAssign)}
            onChange={(v) => setValue("autoAssign", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("On move to started status, assign to yourself")}
          description={p(
            "When you move an unassigned issue to started, it will be automatically assigned to you",
          )}
        >
          <SettingsToggle
            label={p("On move to started status, assign to yourself")}
            checked={Boolean(values.assignStarted)}
            onChange={(v) => setValue("assignStarted", v)}
          />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection className="personal-language-section">
        <PersonalRow
          title={p("Language")}
          description={p("Choose the language used throughout the application")}
        >
          <PersonalSelect
            label={p("Language")}
            value={locale === "zh-CN" ? "简体中文" : "English"}
            options={localizedOptions(p, ["English", "简体中文"])}
            onChange={(value) => {
              const next = value === "简体中文" ? "zh-CN" : "en-US";
              setLocale(next);
              setValue("language", next);
            }}
          />
        </PersonalRow>
      </PersonalSection>
    </>
  );
}

function Profile({ data, onReload, onBack, p }: PersonalProps) {
  const { t } = useI18n();
  const desktop = useDesktopSettings();
  const current = data.userSettings[data.viewer.id];
  const viewerUsername = data.viewer.username || current?.username || data.viewer.name;
  // The profile follows the server's copy (a page painted from a cached workspace snapshot shows the confirmed one)
  // until the viewer edits a field.
  const [displayName, setDisplayName] = useServerDraft(data.viewer.displayName);
  const [username, setUsername] = useServerDraft(viewerUsername);
  const [jobTitle, setJobTitle] = useServerDraft(current?.jobTitle || "");
  const [busy, setBusy] = useState(false);
  const [leaveOpen, setLeaveOpen] = useState(false);
  const dirty =
    displayName !== data.viewer.displayName ||
    username !== (viewerUsername) ||
    jobTitle !== (current?.jobTitle || "");
  const save = async () => {
    setBusy(true);
    try {
      await updateAccountProfile({
        displayName,
        username,
        jobTitle,
        avatarUrl: data.viewer.avatarUrl,
      });
      refreshAfterConfirmedWrite(onReload);
      toast.success(p("Profile updated"));
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : p("Could not update profile"),
      );
    } finally {
      setBusy(false);
    }
  };
  const leave = async () => {
    setBusy(true);
    try {
      await removeMember(data.workspace.urlKey, data.viewer.id);
      setLeaveOpen(false);
      onBack();
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : p("Could not leave workspace"),
      );
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <PersonalPageTitle>{p("Profile")}</PersonalPageTitle>
      <PersonalSection>
        <PersonalRow title={p("Profile picture")}>
          <UserAvatar className="personal-avatar" name={displayName} avatarUrl={data.viewer.avatarUrl} userId={data.viewer.id} />
        </PersonalRow>
        <PersonalRow title={p("Email")}>
          <span className="personal-static" data-i18n-ignore>
            {data.viewer.email || (desktop ? t("No email address") : '')}
          </span>
          <button
            type="button"
            className="personal-icon-action"
            aria-label={p("Change email")}
            title={p("Change email")}
          >
            {desktop ? <Pencil size={14} /> : <ProfileEditGlyph />}
          </button>
        </PersonalRow>
        <PersonalRow title={p("Full name")}>
          <input
            data-i18n-ignore
            className="personal-input"
            aria-label={p("Full name")}
            value={displayName}
            onChange={(e) => setDisplayName(e.target.value)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Title")}
          description={p("Your job title or role")}
        >
          <input
            data-i18n-ignore
            className="personal-input"
            aria-label={p("Title")}
            placeholder={p("Software engineer")}
            value={jobTitle}
            onChange={(e) => setJobTitle(e.target.value)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Username")}
          description={p("One word, like a nickname or first name")}
        >
          <input
            data-i18n-ignore
            className="personal-input"
            aria-label={p("Username")}
            placeholder={p("username")}
            value={username}
            onChange={(e) => setUsername(e.target.value.replace(/\s+/g, "").toLowerCase())}
          />
        </PersonalRow>
      </PersonalSection>
      {dirty && (
        <div className="personal-save-bar">
          {!busy && <UnsavedSettings />}
          <Action
            onClick={() => {
              setDisplayName(data.viewer.displayName);
              setUsername(viewerUsername);
              setJobTitle(current?.jobTitle || "");
            }}
          >
            {p("Cancel")}
          </Action>
          <Action
            primary
            disabled={busy || !displayName.trim() || !username.trim()}
            onClick={() => void save()}
          >
            {busy ? p("Saving…") : p("Update")}
          </Action>
        </div>
      )}
      <PersonalSection title={p("Workspace access")}>
        <PersonalRow title={p("Remove yourself from workspace")} danger>
          <Action danger onClick={() => setLeaveOpen(true)}>
            {p("Leave workspace")}
          </Action>
        </PersonalRow>
      </PersonalSection>
      <Dialog open={leaveOpen} onOpenChange={setLeaveOpen}>
        <DialogContent className="personal-dialog">
          <DialogTitle>
            {p("Leave workspace")}{" "}
            <span data-i18n-ignore>{data.workspace.name}</span>
            {p("?")}
          </DialogTitle>
          <p>
            {p(
              "You will lose access to this workspace. An administrator must invite you again to restore access.",
            )}
          </p>
          <footer>
            <Action onClick={() => setLeaveOpen(false)}>{p("Cancel")}</Action>
            <Action danger disabled={busy} onClick={() => void leave()}>
              {p("Leave workspace")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
    </>
  );
}

const EXPORT_PENDING: ReadonlyArray<PersonalDataExport["status"]> = ["queued", "running"];

/** Account › Security & access › "Download your data" (below the sections the reference page has): request a zip of your own data, then download it until it expires. */
function YourData({ p }: { p: PersonalTranslate }) {
  const { locale } = useI18n();
  const [exports, setExports] = useState<PersonalDataExport[]>([]);
  const [busy, setBusy] = useState(false);
  const refresh = useCallback(async () => {
    try {
      const items = await fetchPersonalDataExports();
      setExports(Array.isArray(items) ? items : []);
    } catch {
      setExports([]);
    }
  }, []);
  useEffect(() => {
    queueMicrotask(() => void refresh());
  }, [refresh]);
  const latest = exports[0];
  const pending = Boolean(latest && EXPORT_PENDING.includes(latest.status));
  useEffect(() => {
    if (!pending) return;
    const timer = window.setInterval(() => void refresh(), 3000);
    return () => window.clearInterval(timer);
  }, [pending, refresh]);
  const request = async () => {
    setBusy(true);
    try {
      const item = await requestPersonalDataExport();
      setExports((current) => [item, ...current.filter((existing) => existing.id !== item.id)]);
      toast.success(p("We're preparing your data. It's ready in a few minutes."));
    } catch (error) {
      toast.error(
        error instanceof ApiError && error.status === 429
          ? p("You can request up to 3 exports a day. Try again later.")
          : error instanceof Error
            ? error.message
            : p("Could not request your data"),
      );
    } finally {
      setBusy(false);
    }
  };
  const ready = latest?.status === "completed" && latest.downloadUrl ? latest : undefined;
  const expires = ready?.expiresAt
    ? new Intl.DateTimeFormat(locale === "zh-CN" ? "zh-CN" : "en-US", { dateStyle: "medium" }).format(new Date(ready.expiresAt))
    : "";
  const status = pending
    ? p("Preparing your data…")
    : ready
      ? `${p("Ready to download until")} ${expires}`
      : latest?.status === "failed"
        ? p("The last export failed. Request a new one.")
        : latest?.status === "expired"
          ? p("The last export expired. Request a new one.")
          : "";
  return (
    <PersonalSection title={p("Your data")}>
      <PersonalRow
        title={p("Download your data")}
        description={status || p("A zip of JSON files with your profile, sign-in methods, sessions, agent chats, settings and the content you created. The download link expires after 7 days.")}
      >
        {ready ? (
          <a className="personal-action primary" href={ready.downloadUrl} download>
            {p("Download")}
          </a>
        ) : null}
        <Action disabled={busy || pending} onClick={() => void request()}>
          {pending ? p("Preparing…") : p("Request export")}
        </Action>
      </PersonalRow>
    </PersonalSection>
  );
}

/** Account › Security & access › "Delete account": deletes the account after the person types their email. */
function DeleteAccount({ data, p }: { data: PersonalProps["data"]; p: PersonalTranslate }) {
  const [open, setOpen] = useState(false);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const expected = data.viewer.email || data.viewer.displayName;
  const confirmed = typed.trim().toLowerCase() === expected.toLowerCase() && expected !== "";
  const remove = async () => {
    if (!confirmed) return;
    setBusy(true);
    try {
      await deleteAccount(typed.trim());
      clearTitleRecoveries(data.viewer.id);
      ClientStorage.clearCodingQueues(data.viewer.id);
      window.location.assign("/");
    } catch (error) {
      toast.error(
        error instanceof ApiError && error.code === "LAST_ADMIN"
          ? p("You're the only owner or admin of a workspace. Make someone else an admin, or delete the workspace, before deleting your account.")
          : error instanceof Error
            ? error.message
            : p("Could not delete your account"),
      );
      setBusy(false);
    }
  };
  return (
    <>
      <PersonalSection title={p("Danger zone")}>
        <PersonalRow
          title={p("Delete account")}
          description={p("Permanently delete your account and personal data in every workspace")}
          danger
        >
          <Action
            danger
            onClick={() => {
              setTyped("");
              setOpen(true);
            }}
          >
            {p("Delete account…")}
          </Action>
        </PersonalRow>
      </PersonalSection>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="personal-dialog personal-delete-account-dialog">
          <DialogTitle>{p("Delete your account?")}</DialogTitle>
          <p>
            {p(
              "Your profile, sign-in methods, sessions, passkeys, API keys, connected apps, agent chats, search history and notification settings are deleted in every workspace. Issues, comments and documents you created stay, shown as “Deleted user”. This can’t be undone.",
            )}
          </p>
          <label className="personal-dialog-field">
            <span>{p(data.viewer.email ? "Type your email to confirm" : "Type your name to confirm")}</span>
            <input
              autoFocus
              data-i18n-ignore
              className="personal-input"
              aria-label={p(data.viewer.email ? "Type your email to confirm" : "Type your name to confirm")}
              placeholder={expected}
              value={typed}
              onChange={(event) => setTyped(event.target.value)}
            />
          </label>
          <footer>
            <Action onClick={() => setOpen(false)}>{p("Cancel")}</Action>
            <Action danger disabled={busy || !confirmed} onClick={() => void remove()}>
              {busy ? p("Deleting…") : p("Delete account")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
    </>
  );
}

function ProfileEditGlyph() {
  return (
    <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16" fill="currentColor">
      <path d="M10.1805 3.34195L4.14166 9.416C5.32948 9.77021 6.29238 10.6629 6.74008 11.8184L12.6877 5.8425C11.6642 5.22123 10.8043 4.36352 10.1805 3.34195Z" />
      <path d="M13.7391 4.71631C14.1575 4.02948 14.0727 3.11738 13.4846 2.5219C12.8908 1.92072 11.9784 1.83892 11.298 2.27649C11.8547 3.31132 12.7037 4.15999 13.7391 4.71631Z" />
      <path d="M3.03104 10.7502C4.30296 10.7658 5.36645 11.7423 5.49783 13.0114C4.83268 13.426 3.40197 13.7922 2.53114 13.9886C2.2001 14.0632 1.92026 13.7602 2.02075 13.4373C2.25326 12.6902 2.64592 11.5136 3.03104 10.7502Z" />
    </svg>
  );
}

function Notifications({ data, values, setValue, onReload, onNavigate, p, notificationChannel, onNavigateNotification }: PersonalProps) {
  const { formatDate } = useI18n();
  const phone = usePhoneLayout();
  const chat = useChatPlatform(data);
  // Lark/Feishu personal notifications need a healthy integration and the member's linked account.
  const chatIntegration = useChatIntegrationSettings(chat.provider);
  const chatState = chatPersonalState(chatIntegration.settings, chatIntegration.loading);
  const initial = useMemo(
    () =>
      data.notificationPreferences?.[data.viewer.id] ??
      defaultNotificationPreferences(data.viewer.id),
    [data.notificationPreferences, data.viewer.id],
  );
  const [preferences, setPreferences] = useState(initial);
  const [pushSubscriptions, setPushSubscriptions] = useState(
    data.pushSubscriptions ?? [],
  );
  const pushRead = useRef(0);
  const loadPushSubscriptions = useCallback(async () => {
    const read = ++pushRead.current;
    const devices = await listPushSubscriptions();
    if (read === pushRead.current) setPushSubscriptions(devices);
  }, []);
  const [channel, setChannel] = useState<
    NotificationSettingsView | null
  >(notificationChannel ?? null);
  useResetOnChange([notificationChannel], () => setChannel(notificationChannel ?? null))
  const openChannel = (next: NotificationSettingsView|null) => { setChannel(next); onNavigateNotification?.(next ?? undefined) };
  useResetOnChange([initial], () => setPreferences(initial))
  const [display, saveDisplay] = useInboxDisplayOptions(values.priorityInbox)
  const changePriority = (priorityInbox: boolean) => saveDisplay({ ...display, priorityInbox })
  const [priorityRules, setPriorityRules] = usePriorityInboxRules()
  const priorityTypes = Object.values(priorityRules).filter(Boolean).length
  useEffect(() => {
    void loadPushSubscriptions().catch(() => undefined);
  }, [loadPushSubscriptions]);
  const removeDevice = (id: string) => deletePushSubscription(id).then(() => {
    ++pushRead.current;
    setPushSubscriptions(current => current.filter(item => item.id !== id));
    refreshAfterConfirmedWrite(() => {
      if (currentWorkspaceKey() === data.workspace.urlKey) return loadPushSubscriptions();
    });
  }).catch(error => toast.error(error instanceof Error ? error.message : p('Could not remove device')));
  const save = async (next: NotificationPreferences) => {
    const before = preferences;
    setPreferences(next);
    try {
      setPreferences(await updateNotificationPreferences(next));
      refreshAfterConfirmedWrite(onReload);
    } catch (error) {
      setPreferences(before);
      toast.error(
        error instanceof Error
          ? error.message
          : p("Could not save notifications"),
      );
    }
  };
  if (channel === 'priority-filter') return <>
    <button className="settings-notification-back" type="button" onClick={()=>openChannel(null)}><ChevronLeft size={14}/>{p('Notifications')}</button>
    <PersonalPageTitle description={p("Choose which notifications are treated as priority")}>{p("Priority notifications")}</PersonalPageTitle>
    <PriorityInboxSettings
      priorityInboxEnabled={display.priorityInbox}
      onEnablePriorityInbox={() => changePriority(true)}
      onChange={setPriorityRules}
    />
  </>;
  if (channel === 'chat' && chat.provider) return <NotificationChannelSettings channel="chat" name={chat.name} preferences={preferences} save={save} onBack={() => openChannel(null)} p={p}
    locked={chatState !== "ready"}
    notice={chatState !== "ready" && <PersonalRow title={chat.format(p(CHAT_PERSONAL_STATE_COPY[chatState]))} description={chatState === "not_linked" ? p("Linking only maps your chat account to your Flow account; messages show only what you can open in Flow.") : undefined}>
      {chatState === "not_linked" && <Action onClick={() => onNavigate("connections")}>{p("Connected accounts")}</Action>}
    </PersonalRow>} />;
  if (channel === 'desktop' || channel === 'email') return <>
    <NotificationChannelSettings channel={channel} preferences={preferences} save={save} onBack={()=>openChannel(null)} p={p}/>
    {channel === 'desktop' && <PersonalSection title={p('Devices')}>
      {pushSubscriptions.map(item => <PersonalRow key={item.id} icon={<Monitor />} title={<span data-i18n-ignore>{item.userAgent || p('Web browser')}</span>} description={`${p('Enabled')} ${formatDate(item.createdAt, { dateStyle: 'medium' })}`}>
        <Action danger onClick={() => void removeDevice(item.id)}>{p('Remove')}</Action>
      </PersonalRow>)}
      {!pushSubscriptions.length && <PersonalRow title={p('No browser push devices')} description={p('Browser devices appear here after notification permission is granted.')} />}
    </PersonalSection>}
  </>;
  return (
    <>
      <PersonalPageTitle>{p("Notifications")}</PersonalPageTitle>
      <PersonalSection
        title={p("Inbox")}
        description={p("Manage how notifications are organized in your inbox")}
      >
        <PersonalRow
          title={p("Priority inbox")}
          description={p("Separate important notifications from the rest of your inbox")}
        >
          <SettingsToggle
            label={p("Priority inbox")}
            checked={display.priorityInbox}
            onChange={changePriority}
          />
        </PersonalRow>
        <PersonalRow
          className={display.priorityInbox ? "personal-row-link" : "personal-row-link is-disabled"}
          title={p("Priority notifications")}
          description={p("Choose which notifications are treated as priority")}
          role="button"
          tabIndex={display.priorityInbox ? 0 : -1}
          onClick={() => { if (display.priorityInbox) openChannel("priority-filter"); }}
          onKeyDown={(event) => { if (display.priorityInbox && (event.key === "Enter" || event.key === " ")) { event.preventDefault(); openChannel("priority-filter"); } }}
        >
          <span className="personal-row-link-meta">{phone ? <><span className="personal-priority-count">{priorityTypes} {p("types")}</span><NotificationChevron /></> : <>{priorityTypes} {p("types")}<ChevronRight size={14} /></>}</span>
        </PersonalRow>
      </PersonalSection>
      <PersonalSection
        title={p("Push notifications")}
        description={p(
          "Choose which notifications are pushed to your devices. All notifications will still appear in your inbox.",
        )}
      >
        <NotificationChannel
          icon={phone ? <ViewGlyph icon="Computer" color="currentColor" /> : <Monitor />}
          href={`${settingsPath(data.workspace.urlKey, 'notifications')}/desktop`}
          enabled={preferences.desktop.enabled}
          title={p("Desktop")}
          status={p(preferences.desktop.enabled ? "Enabled" : "Disabled")}
          onClick={() => openChannel("desktop")}
        />
        <NotificationChannel
          icon={phone ? <ViewGlyph icon="MobilePhone" color="currentColor" /> : <Smartphone />}
          title={p("Mobile")}
          status={p("Not available in Flow web")}
          disabled
        />
        <NotificationChannel
          icon={phone ? <ViewGlyph icon="Email" color="currentColor" /> : <Mail />}
          href={`${settingsPath(data.workspace.urlKey, 'notifications')}/email`}
          enabled={preferences.email.enabled}
          title={p("Email")}
          status={p(
            preferences.email.enabled
              ? "Enabled for all notifications"
              : "Disabled",
          )}
          onClick={() => openChannel("email")}
        />
        {chat.provider ? <NotificationChannel
          icon={<IntegrationBrandIcon provider={chat.provider} size={16} />}
          href={`${settingsPath(data.workspace.urlKey, 'notifications')}/chat`}
          enabled={chatState === 'ready' && chatChannelPreferences(preferences).enabled}
          title={chat.name}
          status={chatState === "ready" ? p(chatChannelPreferences(preferences).enabled ? "Enabled" : "Disabled") : chat.format(p(CHAT_PERSONAL_STATE_COPY[chatState]))}
          entityName
          onClick={() => openChannel("chat")}
        /> : <NotificationChannel
          icon={phone ? <NotificationSlackGlyph /> : <MessageCircle />}
          title={chat.name}
          status={p("Not connected")}
          entityName
          disabled
        />}
      </PersonalSection>
      <PersonalSection
        grouped
        title={p("Updates from Flow")}
        description={p(
          "Subscribe to product announcements and important changes from the Flow team",
        )}
      >
        <SettingsGroup title={p("Changelog")}>
        <PersonalRow
          title={p("Show updates in sidebar")}
          description={p(
            "Highlight new features and improvements in the app sidebar",
          )}
        >
          <SettingsToggle
            label={p("Show updates in sidebar")}
            checked={Boolean(values.changelogUpdates)}
            onChange={(v) => setValue("changelogUpdates", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Changelog newsletter")}
          description={p(
            "Receive an email twice a month highlighting new features and improvements",
          )}
        >
          <SettingsToggle
            label={p("Changelog newsletter")}
            checked={Boolean(values.changelogNewsletter)}
            onChange={(v) => setValue("changelogNewsletter", v)}
          />
        </PersonalRow>
        </SettingsGroup>
        <SettingsGroup title={p("Marketing")}>
        <PersonalRow
          title={p("Marketing and onboarding")}
          description={p(
            "Occasional updates to help you get the most out of Flow",
          )}
        >
          <SettingsToggle
            label={p("Marketing and onboarding")}
            checked={Boolean(values.marketingUpdates)}
            onChange={(v) => setValue("marketingUpdates", v)}
          />
        </PersonalRow>
        </SettingsGroup>
        <SettingsGroup title={p("Other updates")}>
        <PersonalRow
          title={p("Invite accepted")}
          description={p("Email when invitees accept an invite")}
        >
          <SettingsToggle
            label={p("Invite accepted")}
            checked={Boolean(values.inviteAcceptedUpdates)}
            onChange={(v) => setValue("inviteAcceptedUpdates", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Privacy and legal updates")}
          description={p(
            "Email when privacy policies or terms of service change",
          )}
        >
          <SettingsToggle
            label={p("Privacy and legal updates")}
            checked={Boolean(values.privacyUpdates)}
            onChange={(v) => setValue("privacyUpdates", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Data processing agreement (DPA)")}
          description={p("Email when our DPA changes")}
        >
          <SettingsToggle
            label={p("Data processing agreement")}
            checked={Boolean(values.dpaUpdates)}
            onChange={(v) => setValue("dpaUpdates", v)}
          />
        </PersonalRow>
        </SettingsGroup>
      </PersonalSection>
    </>
  );
}

function NotificationChannel({
  icon,
  title,
  status,
  onClick,
  disabled,
  entityName,
  href,
  enabled,
}: {
  icon: ReactNode;
  title: string;
  status: string;
  onClick?: () => void;
  disabled?: boolean;
  entityName?: boolean;
  href?: string;
  enabled?: boolean;
}) {
  const desktop = useDesktopSettings();
  const phone = usePhoneLayout();
  if (phone) return <div className="personal-channel">
    <span className="personal-channel-icon">{icon}</span>
    <span><strong data-i18n-ignore={entityName || undefined}>{title}</strong><small><i className={`personal-channel-status${enabled ? ' is-enabled' : ''}`} aria-hidden="true"/>{status}</small></span>
    <NotificationChevron />
    {href && !disabled ? <NavLink className="personal-channel-action" aria-label={title} to={href} onClick={event => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && onClick) { event.preventDefault(); onClick(); } }} /> : <button type="button" className="personal-channel-action" aria-label={title} disabled={disabled} onClick={onClick} />}
  </div>;
  const content = <><span className="personal-channel-icon">{icon}</span><span><strong data-i18n-ignore={entityName || undefined}>{title}</strong><small>{desktop && enabled !== undefined && <i className={`personal-channel-status${enabled ? ' is-enabled' : ''}`} aria-hidden="true"/>}{status}</small></span><ChevronDown size={14}/></>;
  if (desktop && href && !disabled) return <NavLink className="personal-channel" to={href} onClick={event => { if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && onClick) { event.preventDefault(); onClick(); } }}>{content}</NavLink>;
  return (
    <button className="personal-channel" disabled={disabled} onClick={onClick}>
      {content}
    </button>
  );
}

function CodeThemeSelect({
  value,
  onChange,
  p,
}: {
  value: string;
  onChange: (value: string) => void;
  p: PersonalProps["p"];
}) {
  return (
    <PersonalSelect
      label={p("Code theme")}
      value={value && value !== "undefined" ? value : MATCH_INTERFACE_CODE_THEME}
      options={localizedOptions(p, [
        MATCH_INTERFACE_CODE_THEME,
        "Flow Light",
        "Flow Dark",
        "GitHub Light",
        "GitHub Dark",
      ])}
      onChange={onChange}
    />
  );
}

function CodeReviews({
  values,
  setValue,
  onNavigate,
  onCreateSigningKey,
  onOpenCodingTools,
  p,
}: PersonalProps) {
  return (
    <>
      <PersonalPageTitle
        description={p(
          "Review GitHub pull requests and agent code diffs in Flow",
        )}
      >
        {p("Code & reviews")}
      </PersonalPageTitle>
      <PersonalSection>
        <PersonalRow
          title={p("Enable code reviews")}
          description={p(
            "Review GitHub pull requests, accessible from the sidebar",
          )}
        >
          <SettingsToggle
            label={p("Enable code reviews")}
            checked={Boolean(values.codeReviewsEnabled)}
            onChange={(v) => setValue("codeReviewsEnabled", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Code theme")}
          description={p("Syntax highlighting theme used in code diffs")}
        >
          <CodeThemeSelect value={String(values.codeTheme)} p={p} onChange={(v) => setValue("codeTheme", v)} />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection
        title={p("Notifications")}
        description={p(
          "Choose which review activity appears in your Flow inbox and push notifications",
        )}
      >
        <PersonalRow
          title={p("Comments & reviews")}
          description={p("Comments, mentions, and submitted reviews")}
        >
          <PersonalSelect
            label={p("Comments & reviews")}
            value={String(values.reviewCommentsFilter)}
            options={localizedOptions(p, [
              "All",
              "Exclude Bots",
              "Mentions only",
            ])}
            onChange={(v) => setValue("reviewCommentsFilter", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Review requests")}
          description={p("Requests for your personal review")}
        >
          <SettingsToggle
            label={p("Review requests")}
            checked={Boolean(values.reviewRequests)}
            onChange={(v) => setValue("reviewRequests", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("GitHub team review requests")}
          description={p(
            "Requests for review from your GitHub teams with 10 or fewer members",
          )}
        >
          <SettingsToggle
            label={p("GitHub team review requests")}
            checked={Boolean(values.githubTeamReviewRequests)}
            onChange={(v) => setValue("githubTeamReviewRequests", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("Checks & merge queue")}
          description={p("Check failures and merge queue updates")}
        >
          <SettingsToggle
            label={p("Checks & merge queue")}
            checked={Boolean(values.checksMergeQueue)}
            onChange={(v) => setValue("checksMergeQueue", v)}
          />
        </PersonalRow>
      </PersonalSection>
      <PersonalSection title={p("Signed commits")}>
        <PersonalRow
          title={p("Require signed commits")}
          description={p(
            "Users must upload a signing key before starting a coding session",
          )}
        >
          <SettingsToggle
            label={p("Require signed commits")}
            checked={Boolean(values.requireSignedCommits)}
            onChange={(v) => setValue("requireSignedCommits", v)}
            disabled
          />
        </PersonalRow>
        <PersonalRow
          title={p("Commit signing key")}
          description={p("Coding sessions use this key to sign your commits")}
        >
          <Action
            onClick={() =>
              onCreateSigningKey
                ? onCreateSigningKey()
                : onNavigate("account-security")
            }
          >
            {p("Add key")}
          </Action>
        </PersonalRow>
      </PersonalSection>
      <PersonalSection title={p("External tools")}>
        <PersonalRow
          title={p("Configure coding tools")}
          description={p(
            "Configure the external coding tools you can open issues in",
          )}
        >
          <Action onClick={() => onOpenCodingTools?.()}>{p("Configure")}</Action>
        </PersonalRow>
        <PersonalRow
          title={p("Git attachment format")}
          description={p("The format of GitHub/GitLab attachments on issues")}
        >
          <PersonalSelect
            label={p("Git attachment format")}
            value={String(values.gitAttachmentFormat)}
            options={[
              { value: "Title", label: p("Issue title") },
              { value: "URL", label: "URL", entityName: true },
              { value: "Title and URL", label: p("Title and URL") },
            ]}
            onChange={(v) => setValue("gitAttachmentFormat", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("On git branch copy, move issue to started status")}
          description={p(
            "After copying the git branch name, issue status is moved to the team’s first started workflow status.",
          )}
        >
          <SettingsToggle
            label={p("On git branch copy, move issue to started status")}
            checked={Boolean(values.gitBranchMoveStarted)}
            onChange={(v) => setValue("gitBranchMoveStarted", v)}
          />
        </PersonalRow>
        <PersonalRow
          title={p("On open in coding tool, move issue to started status")}
          description={p(
            "After opening an issue in a coding tool or copying as prompt, issue status is moved to the team’s first started workflow status.",
          )}
        >
          <SettingsToggle
            label={p("On open in coding tool, move issue to started status")}
            checked={Boolean(values.codingToolMoveStarted)}
            onChange={(v) => setValue("codingToolMoveStarted", v)}
          />
        </PersonalRow>
      </PersonalSection>
    </>
  );
}

function Security(props: PersonalProps) {
  if (props.signingKeyMode === "new") {
    return (
      <CommitSigningKeyCreatePage
        onCancel={() => props.onNavigate("account-security")}
        onReload={props.onReload}
        p={props.p}
      />
    );
  }
  if (props.apiKeyMode === "new") {
    return (
      <APIKeyCreatePage
        data={props.data}
        onCreated={
          props.onOpenAPIKey
            ? (created, secret) => {
                pendingAPIKeySecrets.set(created.id, secret);
                props.onOpenAPIKey?.(created);
              }
            : undefined
        }
        onCancel={() => props.onNavigate("account-security")}
        onReload={props.onReload}
        p={props.p}
      />
    );
  }
  if (props.apiKeyMode === "edit") {
    const key = (props.data.apiKeys ?? []).find(
      (item) => item.id === props.apiKeyId && !item.revokedAt,
    );
    return key ? (
      <APIKeyCreatePage
        data={props.data}
        apiKey={key}
        onCancel={() => {
          if (props.onOpenAPIKey) props.onOpenAPIKey(key);
          else props.onNavigate("account-security");
        }}
        onSaved={(updated) => {
          if (props.onOpenAPIKey) props.onOpenAPIKey(updated);
          else props.onNavigate("account-security");
        }}
        onReload={props.onReload}
        p={props.p}
      />
    ) : (
      <div className="settings-not-found">
        <strong>{props.p("API key not found")}</strong>
        <span>{props.p("This API key may have been revoked or removed")}</span>
      </div>
    );
  }
  if (props.apiKeyMode === "detail") {
    const key = (props.data.apiKeys ?? []).find(
      (item) => item.id === props.apiKeyId && !item.revokedAt,
    );
    return key ? (
      <APIKeyDetailPage
        data={props.data}
        apiKey={key}
        onBack={() => props.onNavigate("account-security")}
        onEdit={
          props.onEditAPIKey
            ? () => props.onEditAPIKey?.(key)
            : undefined
        }
        onReload={props.onReload}
        p={props.p}
      />
    ) : (
      <div className="settings-not-found">
        <strong>{props.p("API key not found")}</strong>
        <span>{props.p("This API key may have been revoked or removed")}</span>
      </div>
    );
  }
  return <SecurityOverview {...props} />;
}

function SecurityOverview({
  data,
  onNavigate,
  onCreateAPIKey,
  onCreateSigningKey,
  onEditAPIKey,
  onOpenAPIKey,
  onLogout,
  onReload,
  p,
}: PersonalProps) {
  const { formatDate, locale } = useI18n();
  const desktop = useDesktopSettings();
  const [sessions, setSessions] = useState<
    Awaited<ReturnType<typeof fetchAccountSessions>>
  >([]);
  const [passkeys, setPasskeys] = useState<Passkey[]>([]);
  const [signingKey, setSigningKey] = useState<CommitSigningKey | null>(null);
  const [passkeyBusy, setPasskeyBusy] = useState(false);
  const [editingPasskeyId, setEditingPasskeyId] = useState<string | null>(null);
  const [passkeyNameDraft, setPasskeyNameDraft] = useState("");
  const [passkeyRevoke, setPasskeyRevoke] = useState<Passkey | null>(null);
  const [signingKeyOpen, setSigningKeyOpen] = useState(false);
  const [signingKeyName, setSigningKeyName] = useState("");
  const [signingKeyValue, setSigningKeyValue] = useState("");
  const [signingKeyBusy, setSigningKeyBusy] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [selectedSession, setSelectedSession] = useState<AccountSessionInfo | null>(null);
  const [showAllSessions, setShowAllSessions] = useState(false);
  const [sessionAction, setSessionAction] = useState<AccountSessionInfo | null>(null);
  const [sessionActionBusy, setSessionActionBusy] = useState(false);
  const [sessionsBusy, setSessionsBusy] = useState(false);
  const sessionsBusyRef = useRef(false);
  const refreshSessions = useCallback(async () => {
    if (sessionsBusyRef.current) return;
    sessionsBusyRef.current = true;
    setSessionsBusy(true);
    try {
      setSessions(await fetchAccountSessions());
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : p("Could not load security information"),
      );
    } finally {
      sessionsBusyRef.current = false;
      setSessionsBusy(false);
    }
  }, [p]);
  useEffect(() => {
    // load() flips the loading state up front; start it from a microtask so the effect itself never sets state.
    queueMicrotask(() => { void refreshSessions(); });
  }, [refreshSessions]);
  useEffect(() => {
    void fetchPasskeys()
      .then(setPasskeys)
      .catch(() => setPasskeys([]));
    void fetchCommitSigningKey()
      .then(setSigningKey)
      .catch(() => setSigningKey(null));
  }, []);
  // The account endpoint does not guarantee ordering; the settings page
  // presents the most recently active devices first, just like the native
  // security surface.
  const other = [...sessions]
    .filter((item) => !item.current)
    .sort(
      (left, right) =>
        new Date(right.lastSeenAt).getTime() -
        new Date(left.lastSeenAt).getTime(),
    );
  const visibleOther = showAllSessions ? other : other.slice(0, 5);
  const apiKeys = (data.apiKeys ?? []).filter(
    // OAuth access tokens belong to Authorized applications, not here.
    (item) => item.creatorId === data.viewer.id && !item.revokedAt && !item.oauthClientId,
  );
  const canCreateAPIKey = roleSatisfiesSecurityPermission(
    data.viewerRole,
    data.workspaceSettings?.apiKeyPermission ?? "members",
  );
  const apiKeyCreateDisabledReason =
    data.viewerRole === "guest"
      ? p("Guest users cannot create personal API keys")
      : p("Personal API keys are not enabled for this workspace");
  const [revokeKey, setRevokeKey] = useState<APIKey | null>(null);
  const [revokeAuthorization, setRevokeAuthorization] =
    useState<OAuthAuthorization | null>(null);
  const revoke = async () => {
    try {
      await revokeOtherAccountSessions();
      setSessions(current => current.filter(item => item.current));
      setConfirmOpen(false);
      toast.success(p("Other sessions revoked"));
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : p("Could not revoke sessions"),
      );
    }
  };
  const confirmSessionAction = async () => {
    const session = sessionAction;
    if (!session || sessionActionBusy) return;
    setSessionActionBusy(true);
    try {
      if (session.current) {
        setSessionAction(null);
        setSelectedSession(null);
        await (onLogout ? onLogout() : logoutAccount());
      } else {
        await revokeAccountSession(session.id);
        setSessions(current => current.filter(item => item.id !== session.id));
        setSessionAction(null);
        setSelectedSession(null);
        toast.success(p("Session revoked"));
      }
    } catch (error) {
      toast.error(
        error instanceof Error
          ? error.message
          : p(session.current ? "Could not log out" : "Could not revoke session"),
      );
    } finally {
      setSessionActionBusy(false);
    }
  };
  const passkeyUnavailableReason = (() => {
    if (typeof window === "undefined") {
      return p("Passkey enrollment is not available on this server.");
    }
    if (
      !("PublicKeyCredential" in window) ||
      !("credentials" in navigator) ||
      typeof navigator.credentials?.create !== "function"
    ) {
      return p("Passkey enrollment is not available on this browser.");
    }
    // WebAuthn forbids an IP literal as an RP ID. Chromium treats HTTP IP
    // origins as secure contexts, so isSecureContext alone is not enough to
    // prevent a registration that the server can never verify.
    const host = window.location.hostname;
    const isIPv4 = /^(?:\d{1,3}\.){3}\d{1,3}$/.test(host);
    const isIPv6 = host.includes(":");
    if (isIPv4 || isIPv6) {
      return p(
        "Passkeys are unavailable on IP addresses; use localhost or HTTPS",
      );
    }
    if (!window.isSecureContext) {
      return p("Passkeys require a secure connection");
    }
    return undefined;
  })();
  const canUsePasskeys = !passkeyUnavailableReason;
  const registerPasskey = async () => {
    if (!canUsePasskeys || passkeyBusy) return;
    setPasskeyBusy(true);
    try {
      const isCurrent = captureWriteScope();
      const started = await beginPasskeyRegistration();
      if (!isCurrent()) return;
      const creationOptions = toCredentialCreationOptions(started.options);
      const credential = await navigator.credentials.create({
        publicKey: creationOptions,
      });
      if (!isCurrent()) return;
      if (!(credential instanceof PublicKeyCredential)) {
        throw new Error(p("Passkey registration was canceled"));
      }
      const response = credential.response as AuthenticatorAttestationResponse;
      const saved = await finishPasskeyRegistration({
        registrationId: started.registrationId,
        name: "Passkey",
        credential: serializeCreationCredential(credential, response),
      });
      setPasskeys((current) => [...current, saved]);
      toast.success(p("Passkey added"));
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : p("Unable to add passkey"),
      );
    } finally {
      setPasskeyBusy(false);
    }
  };
  const saveSigningKey = async () => {
    if (!signingKeyName.trim() || !signingKeyValue.trim() || signingKeyBusy)
      return;
    setSigningKeyBusy(true);
    try {
      const saved = await addCommitSigningKey({
        name: signingKeyName.trim(),
        privateKey: signingKeyValue,
      });
      setSigningKey(saved);
      setSigningKeyOpen(false);
      setSigningKeyName("");
      setSigningKeyValue("");
      toast.success(p("Signing key uploaded"));
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : p("Unable to upload signing key"),
      );
    } finally {
      setSigningKeyBusy(false);
    }
  };
  return (
    <>
      <div className="personal-security-page">
      <PersonalPageTitle>{p("Security & access")}</PersonalPageTitle>
      <PersonalSection
        id="sessions"
        className="personal-security-section"
        title={p("Sessions")}
        description={p("Devices logged into your account")}
      >
        {!desktop && <div className="personal-section-action">
          <Action onClick={() => void refreshSessions()} disabled={sessionsBusy}>
            {sessionsBusy ? p("Refreshing…") : p("Refresh")}
          </Action>
        </div>}
        {sessions.filter((item) => item.current).length ? (
          sessions
            .filter((item) => item.current)
            .map((item) => (
            <PersonalRow
              key={item.id}
              className="personal-security-device-row"
              role="button"
              tabIndex={0}
              onClick={(event) => {
                if (event.target instanceof Element && event.target.closest("button")) return;
                setSelectedSession(item);
              }}
              onKeyDown={(event) => {
                if (event.key === "Enter" || event.key === " ") {
                  event.preventDefault();
                  setSelectedSession(item);
                }
              }}
              icon={<BrowserSessionIcon browserType={item.browserType} />}
              title={
                <span data-i18n-ignore>
                  {item.name || p("Current session")}
                </span>
              }
              description={
                <span>
                  <span className="personal-security-current-dot" aria-hidden="true" />
                  <span className="personal-security-current-label">
                    {p("Current session")}
                  </span>
                  {item.location ? ` · ${item.location}` : ""}
                  {item.countryCodes?.length
                    ? ` · (${item.countryCodes.join(", ")})`
                    : ""}
                </span>
              }
            >
              <Action
                onClick={() => setSessionAction(item)}
              >
                {p("Log out")}
              </Action>
            </PersonalRow>
          ))
        ) : (
          <PersonalRow
            className="personal-security-empty-row"
            title={p("No sessions")}
          />
        )}
      </PersonalSection>
      {other.length > 0 && (
        <PersonalSection
          id="sessions-other"
          className="personal-security-section"
          title={`${other.length} ${p(other.length === 1 ? "other session" : "other sessions")}`}
        >
          <div className="personal-section-action">
            <Action danger onClick={() => setConfirmOpen(true)}>
              {p("Revoke all")}
            </Action>
          </div>
          {visibleOther.map((item) => (
            <PersonalRow
              key={item.id}
              className="personal-security-device-row"
              role="button"
              tabIndex={0}
              onClick={(event) => {
                if (event.target instanceof Element && event.target.closest("button")) return;
                setSelectedSession(item);
              }}
              onKeyDown={(event) => {
                if (event.key === "Enter" || event.key === " ") {
                  event.preventDefault();
                  setSelectedSession(item);
                }
              }}
              icon={<BrowserSessionIcon browserType={item.browserType} />}
              title={
                <span data-i18n-ignore>
                  {item.name || p("Signed-in session")}
                </span>
              }
              description={`${item.location ? `${item.location} · ` : ""}${p("Last active")} ${formatDate(item.lastSeenAt, { dateStyle: "medium", timeStyle: "short" })}`}
            >
              <Action danger onClick={() => setSessionAction(item)}>
                {p("Revoke")}
              </Action>
            </PersonalRow>
          ))}
          {other.length > 5 && (
            <div className="personal-security-show-all">
              <button
                type="button"
                className="personal-action"
                onClick={() => setShowAllSessions((current) => !current)}
              >
                {p(showAllSessions ? "Show less" : "Show all")}
              </button>
            </div>
          )}
        </PersonalSection>
      )}
      <PersonalSection
        id="passkeys"
        className="personal-security-section"
        title={
          passkeys.length
            ? `${passkeys.length} ${
                locale === "zh-CN"
                  ? "个通行密钥"
                  : passkeys.length === 1
                    ? "passkey"
                    : "passkeys"
              }`
            : p("Passkeys")
        }
        description={p(
          "Passkeys are a secure way to sign in to your Flow account",
        )}
      >
        {passkeys.length === 0 ? (
          <PersonalRow
            className="personal-security-empty-row"
            title={p("No passkeys registered")}
            description={
              canUsePasskeys
                ? undefined
                : passkeyUnavailableReason
            }
          >
            <Action
              onClick={() => void registerPasskey()}
              disabled={!canUsePasskeys || passkeyBusy}
              title={passkeyUnavailableReason}
            >
              {p("New passkey")}
            </Action>
          </PersonalRow>
        ) : (
          <>
            {passkeys.map((item) =>
              editingPasskeyId === item.id ? (
                <PersonalRow
                  key={item.id}
                  className="personal-security-api-key-row"
                  icon={<KeyRound />}
                  title={
                    <input
                      className="personal-inline-input"
                      aria-label={p("Passkey name")}
                      maxLength={64}
                      value={passkeyNameDraft}
                      onChange={(event) => setPasskeyNameDraft(event.target.value)}
                      onKeyDown={(event) => {
                        if (event.key === "Escape") setEditingPasskeyId(null);
                        if (event.key === "Enter") {
                          event.preventDefault();
                          void updatePasskey(item.id, passkeyNameDraft.trim() || item.name)
                            .then((updated) => {
                              setPasskeys((current) => current.map((key) => key.id === updated.id ? updated : key));
                              setEditingPasskeyId(null);
                            })
                            .catch((error) => toast.error(error instanceof Error ? error.message : p("Could not rename passkey")));
                        }
                      }}
                      autoFocus
                    />
                  }
                  description={p("Press Enter to save or Escape to cancel")}
                >
                  <Action onClick={() => setEditingPasskeyId(null)}>{p("Cancel")}</Action>
                </PersonalRow>
              ) : (
                <PersonalRow
                  key={item.id}
                  className="personal-security-api-key-row"
                  icon={<KeyRound />}
                  title={<span data-i18n-ignore>{item.name}</span>}
                  description={
                    item.lastUsedAt
                      ? `${p("Last used")} ${formatSecurityRelativeDate(
                          item.lastUsedAt,
                          locale,
                        )}`
                      : p("Never used")
                  }
                >
                  <span className="personal-security-key-actions">
                    <Action
                      onClick={() => {
                        setEditingPasskeyId(item.id);
                        setPasskeyNameDraft(item.name);
                      }}
                    >
                      {p("Rename")}
                    </Action>
                    <Action danger onClick={() => setPasskeyRevoke(item)}>
                      {p("Revoke")}
                    </Action>
                  </span>
                </PersonalRow>
              ),
            )}
            <div className="personal-security-section-action">
              <Action onClick={() => void registerPasskey()} disabled={!canUsePasskeys || passkeyBusy} title={passkeyUnavailableReason}>
                {p("New passkey")}
              </Action>
            </div>
          </>
        )}
      </PersonalSection>
      <PersonalSection
        id="personal-api-keys"
        className="personal-security-section personal-security-api-keys"
        title={p("Personal API keys")}
        description={p("Use Flow’s API to build your own integrations")}
      >
        <header className="personal-security-api-key-header">
          <h3 className={apiKeys.length ? undefined : "is-empty"}>
            {apiKeys.length
              ? `${apiKeys.length} ${
                  locale === "zh-CN"
                    ? "个 API 密钥"
                    : apiKeys.length === 1
                      ? "API key"
                      : "API keys"
                }`
              : p("No API keys created")}
          </h3>
          <span>
            <Action
              disabled={!canCreateAPIKey}
              title={!canCreateAPIKey ? apiKeyCreateDisabledReason : undefined}
              onClick={() =>
                onCreateAPIKey ? onCreateAPIKey() : onNavigate("api")
              }
            >
              {p("New API key")}
            </Action>
          </span>
        </header>
        {apiKeys.length > 0 && <div role="list" className="personal-security-api-key-list">
          <SettingsRows items={apiKeys} itemKey={item => item.id} height={66}>{item => (
            <div
              key={item.id}
              className="personal-security-api-key-row"
              role="button"
              tabIndex={0}
              onClick={(event) => {
                if (event.target instanceof Element && event.target.closest("button")) return;
                onOpenAPIKey?.(item);
              }}
              onKeyDown={(event) => {
                if (event.target instanceof Element && event.target.closest("button, input")) return;
                if ((event.key === "Enter" || event.key === " ") && onOpenAPIKey) {
                  event.preventDefault();
                  onOpenAPIKey(item);
                }
              }}
            >
              <span className="personal-security-api-key-icon"><APIKeyGlyph /></span>
              <span className="personal-security-api-key-copy">
                <strong data-i18n-ignore>{item.name}</strong>
                <APIKeyMetadata
                  apiKey={item}
                  data={data}
                  formatDate={formatDate}
                  locale={locale}
                  p={p}
                />
              </span>
              <APIKeyActionsMenu
                apiKey={item}
                onEdit={() => {
                  if (onEditAPIKey) onEditAPIKey(item);
                  else onOpenAPIKey?.(item);
                }}
                onRevoke={() => setRevokeKey(item)}
                p={p}
              />
            </div>
          )}</SettingsRows>
        </div>}
      </PersonalSection>
      <PersonalSection
        id="commit-signing-key"
        className="personal-security-section"
        title={p("Commit signing key")}
        description={p("Coding sessions use this key to sign your commits")}
      >
        <PersonalRow
          className="personal-security-empty-row"
          title={
            signingKey ? (
              <span data-i18n-ignore>{signingKey.name}</span>
            ) : (
              p("No signing key added")
            )
          }
          description={
            signingKey ? (
              <>
                {`${signingKey.type.toUpperCase()} · ${signingKey.fingerprint}`}
                {signingKey.needsReupload ? (
                  <span className="personal-signing-key-reupload" role="status">
                    {p("Upload this key again so coding sessions can sign your commits")}
                  </span>
                ) : null}
              </>
            ) : undefined
          }
        >
          {signingKey?.needsReupload ? (
            <Action
              primary
              onClick={() =>
                onCreateSigningKey
                  ? onCreateSigningKey()
                  : setSigningKeyOpen(true)
              }
            >
              {p("Upload again")}
            </Action>
          ) : null}
          {signingKey ? (
            <Action
              danger
              onClick={() =>
                void removeCommitSigningKey()
                  .then(() => setSigningKey(null))
                  .then(() => toast.success(p("Signing key removed")))
                  .catch((error) =>
                    toast.error(
                      error instanceof Error
                        ? error.message
                        : p("Unable to remove signing key"),
                    ),
                  )
              }
            >
              {p("Remove")}
            </Action>
          ) : (
            <Action
              onClick={() =>
                onCreateSigningKey
                  ? onCreateSigningKey()
                  : setSigningKeyOpen(true)
              }
            >
              {p("Add key")}
            </Action>
          )}
        </PersonalRow>
      </PersonalSection>
      <PersonalSection
        id="authorized-applications"
        className="personal-security-section"
        title={p("Authorized applications")}
        description={p("OAuth applications you’ve approved")}
      >
        {data.oauthAuthorizations
          .filter((item) => item.userId === data.viewer.id && !item.revokedAt)
          .map((item) => (
            <PersonalRow
              key={item.id}
              icon={<KnownAppIcon name={item.clientName} fallback={<ShieldCheck />} />}
              title={<span data-i18n-ignore>{item.clientName}</span>}
              description={
                <span
                  data-i18n-ignore
                >{`MCP · ${item.scopes.join(", ")}`}</span>
              }
            >
              <Action
                danger
                onClick={() => setRevokeAuthorization(item)}
              >
                {p("Revoke")}
              </Action>
            </PersonalRow>
          ))}
        {!data.oauthAuthorizations.some(
          (item) => item.userId === data.viewer.id && !item.revokedAt,
        ) && (
          <PersonalRow
            className="personal-security-empty-row"
            title={p("No authorized applications")}
          />
        )}
      </PersonalSection>
      {/* Flow-only personal data rights, after the sections the reference page has. */}
      <YourData p={p} />
      <DeleteAccount data={data} p={p} />
      <Dialog
        open={Boolean(selectedSession)}
        onOpenChange={(open) => !open && setSelectedSession(null)}
      >
        <DialogContent className="personal-dialog personal-session-dialog">
          {selectedSession && (
            <>
              <header className="personal-session-dialog-header">
                <span className="personal-session-dialog-icon">
                  <BrowserSessionIcon browserType={selectedSession.browserType} />
                </span>
                <div>
                  <DialogTitle>
                    {selectedSession.name || p("Signed-in session")}
                  </DialogTitle>
                  <p>
                    {selectedSession.current
                      ? p("Current session")
                      : p("Signed-in session")}
                  </p>
                </div>
              </header>
              <dl className="personal-session-details">
                <div>
                  <dt>{p("Device")}</dt>
                  <dd>
                    {selectedSession.name ||
                      [selectedSession.browserType, selectedSession.operatingSystem]
                        .filter(Boolean)
                        .join(" on ") ||
                      p("Unknown")}
                  </dd>
                </div>
                <div>
                  <dt>{p("IP address")}</dt>
                  <dd>{selectedSession.ip || p("Unknown")}</dd>
                </div>
                <div>
                  <dt>{p("Last location")}</dt>
                  <dd>{selectedSession.location || p("Unknown")}</dd>
                </div>
                <div>
                  <dt>{p("Original sign in")}</dt>
                  <dd>
                    {formatDate(selectedSession.createdAt, {
                      dateStyle: "medium",
                      timeStyle: "short",
                    })}
                  </dd>
                </div>
              </dl>
              <footer>
                <Action
                  danger
                  disabled={sessionActionBusy}
                  onClick={() => {
                    setSessionAction(selectedSession);
                    setSelectedSession(null);
                  }}
                >
                  {selectedSession.current ? p("Log out") : p("Revoke access")}
                </Action>
              </footer>
            </>
          )}
        </DialogContent>
      </Dialog>
      <Dialog
        open={Boolean(sessionAction)}
        onOpenChange={(open) => !open && setSessionAction(null)}
      >
        <DialogContent className="personal-dialog">
          <DialogTitle>
            {sessionAction?.current ? p("Log out?") : p("Revoke access")}
          </DialogTitle>
          <p>
            {sessionAction?.current
              ? p("You will be logged out from this session")
              : p("This device will no longer be able to access your account")}
          </p>
          <footer>
            <Action
              disabled={sessionActionBusy}
              onClick={() => setSessionAction(null)}
            >
              {p("Cancel")}
            </Action>
            <Action
              danger
              disabled={sessionActionBusy}
              onClick={() => void confirmSessionAction()}
            >
              {sessionAction?.current ? p("Log out") : p("Revoke")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <DialogContent className="personal-dialog">
          <DialogTitle>{p("Revoke all other sessions?")}</DialogTitle>
          <p>{p("Every other device will need to sign in again.")}</p>
          <footer>
            <Action onClick={() => setConfirmOpen(false)}>{p("Cancel")}</Action>
            <Action danger onClick={() => void revoke()}>
              {p("Revoke all")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog open={Boolean(revokeKey)} onOpenChange={(open) => !open && setRevokeKey(null)}>
        <DialogContent className="personal-dialog">
          <DialogTitle>
            {p("Revoke API key?")}
          </DialogTitle>
          <p>{p("Applications using this key will no longer access Flow data.")}</p>
          <footer>
            <Action onClick={() => setRevokeKey(null)}>{p("Cancel")}</Action>
            <Action
              danger
              onClick={() => {
                if (!revokeKey) return;
                const id = revokeKey.id;
                void revokeAPIKey(id)
                  .then(() => refreshAfterConfirmedWrite(onReload))
                  .then(() => setRevokeKey(null))
                  .catch((error) =>
                    toast.error(
                      error instanceof Error
                        ? error.message
                        : p("Could not revoke API key"),
                    ),
                  );
              }}
            >
              {p("Revoke")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog
        open={Boolean(revokeAuthorization)}
        onOpenChange={(open) => !open && setRevokeAuthorization(null)}
      >
        <DialogContent className="personal-dialog">
          <DialogTitle>{p("Revoke authorized application?")}</DialogTitle>
          <p>{p("This application will no longer access your Flow account.")}</p>
          <footer>
            <Action onClick={() => setRevokeAuthorization(null)}>
              {p("Cancel")}
            </Action>
            <Action
              danger
              onClick={() => {
                if (!revokeAuthorization) return;
                const id = revokeAuthorization.id;
                void revokeOAuthAuthorization(id)
                  .then(() => refreshAfterConfirmedWrite(onReload))
                  .then(() => setRevokeAuthorization(null))
                  .catch((error) =>
                    toast.error(
                      error instanceof Error
                        ? error.message
                        : p("Could not revoke authorized application"),
                    ),
                  );
              }}
            >
              {p("Revoke")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog
        open={Boolean(passkeyRevoke)}
        onOpenChange={(open) => !open && setPasskeyRevoke(null)}
      >
        <DialogContent className="personal-dialog">
          <DialogTitle>{p("Revoke passkey?")}</DialogTitle>
          <p>{p("This passkey will no longer be able to sign in to Flow.")}</p>
          <footer>
            <Action onClick={() => setPasskeyRevoke(null)}>{p("Cancel")}</Action>
            <Action
              danger
              onClick={() => {
                if (!passkeyRevoke) return;
                const id = passkeyRevoke.id;
                void deletePasskey(id)
                  .then(() => setPasskeys((current) => current.filter((item) => item.id !== id)))
                  .then(() => setPasskeyRevoke(null))
                  .catch((error) =>
                    toast.error(
                      error instanceof Error
                        ? error.message
                        : p("Unable to revoke passkey"),
                    ),
                  );
              }}
            >
              {p("Revoke")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog open={signingKeyOpen} onOpenChange={setSigningKeyOpen}>
        <DialogContent className="personal-dialog personal-signing-key-dialog">
          <DialogTitle>{p("Add commit signing key")}</DialogTitle>
          <p>{p("Paste an unencrypted SSH or PGP private key. The private material is validated and never stored.")}</p>
          <label>
            {p("Key name")}
            <input
              className="personal-input"
              value={signingKeyName}
              onChange={(event) => setSigningKeyName(event.target.value)}
              placeholder={p("A descriptive name for this key…")}
              autoFocus
            />
          </label>
          <label>
            {p("Private key")}
            <textarea
              className="personal-signing-key-input"
              value={signingKeyValue}
              onChange={(event) => setSigningKeyValue(event.target.value)}
              placeholder={p("Paste your private key here…")}
              spellCheck={false}
              onDragOver={(event) => event.preventDefault()}
              onDrop={(event) => {
                event.preventDefault();
                const file = event.dataTransfer.files[0];
                if (file) void file.text().then(setSigningKeyValue);
              }}
            />
            <small className="personal-signing-key-help">
              {p("You can also drop a key file here")}
            </small>
          </label>
          <footer>
            <Action onClick={() => setSigningKeyOpen(false)} disabled={signingKeyBusy}>
              {p("Cancel")}
            </Action>
            <Action
              primary
              disabled={signingKeyBusy || !signingKeyName.trim() || !signingKeyValue.trim()}
              onClick={() => void saveSigningKey()}
            >
              {p("Upload key")}
            </Action>
          </footer>
        </DialogContent>
      </Dialog>
      </div>
    </>
  );
}

type CommitSigningKeyCreateProps = {
  onCancel: () => void;
  onReload: () => Promise<void>;
  p: PersonalTranslate;
};

/**
 * The signing-key editor is a real settings route, not a confirmation modal.
 * Keeping the upload state local means a private key is never placed in
 * bootstrap data, browser history, or a React prop owned by the overview.
 */
function CommitSigningKeyCreatePage({
  onCancel,
  onReload,
  p,
}: CommitSigningKeyCreateProps) {
  const [name, setName] = useState("");
  const [privateKey, setPrivateKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [dragActive, setDragActive] = useState(false);
  const [error, setError] = useState("");
  const cancelRef = useLatestRef(onCancel);

  // Match the native flow: opening the add route while a key already exists
  // returns to the security inventory instead of allowing a second key.
  useEffect(() => {
    let mounted = true;
    void fetchCommitSigningKey()
      .then((existing) => {
        if (!mounted) return;
        if (existing) {
          cancelRef.current();
          return;
        }
        setLoading(false);
      })
      .catch((requestError) => {
        if (!mounted) return;
        setLoading(false);
        setError(
          requestError instanceof Error
            ? requestError.message
            : p("Unable to read signing key"),
        );
      });
    return () => {
      mounted = false;
    };
  }, [p, cancelRef]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented && !busy) {
        event.preventDefault();
        cancelRef.current();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [busy, cancelRef]);

  const readKeyFile = useCallback(
    async (file: File) => {
      try {
        const contents = await file.text();
        setPrivateKey(contents);
        setName((current) =>
          current.trim() ? current : keyNameFromFilename(file.name),
        );
        setError("");
      } catch (requestError) {
        setError(
          requestError instanceof Error
            ? requestError.message
            : p("Unable to read signing key"),
        );
      }
    },
    [p],
  );

  const submit = async (event: React.FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (busy || loading) return;
    const trimmedName = name.trim();
    const trimmedKey = privateKey.trim();
    if (!trimmedName) {
      setError(p("Key name is required"));
      return;
    }
    if (!trimmedKey) {
      setError(p("Private key is required"));
      return;
    }
    setBusy(true);
    setError("");
    try {
      await addCommitSigningKey({ name: trimmedName, privateKey: trimmedKey });
      toast.success(p("Signing key uploaded"));
      refreshAfterConfirmedWrite(async () => onReload().catch(() => undefined));
      cancelRef.current();
    } catch (requestError) {
      setError(
        requestError instanceof Error
          ? requestError.message
          : p("Unable to upload signing key"),
      );
    } finally {
      setBusy(false);
    }
  };

  const disabled = loading || busy;
  return (
    <div className="personal-signing-key-page">
      <nav
        className="personal-signing-key-breadcrumb"
        aria-label={p("Breadcrumb")}
      >
        <button type="button" onClick={onCancel} disabled={busy}>
          <ChevronDown aria-hidden="true" />
          {p("Security settings")}
        </button>
      </nav>
      <header className="personal-signing-key-header">
        <h1>{p("Add commit signing key")}</h1>
        <p>{p("Coding sessions use this key to sign your commits")}</p>
      </header>
      <section className="personal-signing-key-card">
        <form onSubmit={submit}>
          <label className="personal-signing-key-field">
            <span>{p("Key name")}</span>
            <input
              aria-label={p("Key name")}
              autoComplete="off"
              autoFocus
              disabled={disabled}
              maxLength={255}
              onChange={(event) => {
                setName(event.target.value);
                if (error) setError("");
              }}
              placeholder={p("A descriptive name for this key…")}
              value={name}
            />
          </label>
          <label
            className={`personal-signing-key-field personal-signing-key-drop${dragActive ? " is-drag-active" : ""}`}
            onDragEnter={(event) => {
              event.preventDefault();
              setDragActive(true);
            }}
            onDragOver={(event) => event.preventDefault()}
            onDragLeave={(event) => {
              if (event.currentTarget === event.target) setDragActive(false);
            }}
            onDrop={(event) => {
              event.preventDefault();
              setDragActive(false);
              const file = event.dataTransfer.files[0];
              if (file) void readKeyFile(file);
            }}
          >
            <span>{p("Private key")}</span>
            <textarea
              aria-label={p("Private key")}
              disabled={disabled}
              onChange={(event) => {
                setPrivateKey(event.target.value);
                if (error) setError("");
              }}
              placeholder={p("Paste your private key here…")}
              rows={8}
              spellCheck={false}
              value={privateKey}
            />
            <small>
              {p(
                "Paste an unencrypted SSH or GPG private key or drop a key file here",
              )}
            </small>
          </label>
          {error && (
            <p className="personal-signing-key-error" role="alert">
              {error}
            </p>
          )}
          <footer>
            <button
              className="personal-signing-key-button"
              type="button"
              onClick={onCancel}
              disabled={busy}
            >
              {p("Cancel")}
            </button>
            <button
              className="personal-signing-key-button primary"
              type="submit"
              disabled={disabled || !name.trim() || !privateKey.trim()}
            >
              {p("Upload key")}
            </button>
          </footer>
        </form>
      </section>
    </div>
  );
}

function keyNameFromFilename(filename: string) {
  const basename = filename.trim().split(/[\\/]/).pop() ?? "";
  return basename.replace(/\.(pem|key|txt|asc|gpg|pgp)$/i, "");
}

type APIKeyCreateProps = {
  data: BootstrapData;
  apiKey?: APIKey;
  onCancel: () => void;
  onCreated?: (key: APIKey, secret: string) => void;
  onSaved?: (key: APIKey) => void;
  onReload: () => Promise<void>;
  p: PersonalTranslate;
};

const API_KEY_SCOPES = [
  {
    value: "read",
    label: "Read",
    description: "Read all workspace data available to you",
  },
  {
    value: "write",
    label: "Write",
    description: "Read and write all workspace data available to you",
  },
  {
    value: "create_issues",
    label: "Create issues",
    description: "Create and update issues",
  },
  {
    value: "create_comments",
    label: "Create comments",
    description: "Create issue comments",
  },
  {
    value: "admin",
    label: "Admin",
    description: "Access admin-only API features",
  },
] as const;

function APIKeyCreatePage({
  data,
  apiKey,
  onCancel,
  onCreated,
  onSaved,
  onReload,
  p,
}: APIKeyCreateProps) {
  const editing = Boolean(apiKey);
  // Preserve the server's tri-state policy: null means unrestricted, while
  // an explicit [] means deny-all. Treat an omitted value like null for
  // compatibility with older in-memory fixtures.
  const initialScopes = apiKey?.scopes;
  const initialTeamIds = apiKey?.teamIds ?? [];
  const [name, setName] = useState(apiKey?.name ?? "");
  const [permissionMode, setPermissionMode] = useState<
    "fullAccess" | "selectScope"
  >(apiKey && initialScopes !== null && initialScopes !== undefined
    ? "selectScope"
    : "fullAccess");
  const [selectedScopes, setSelectedScopes] = useState<string[]>(
    initialScopes ?? [],
  );
  const [teamMode, setTeamMode] = useState<"all" | "selectTeams">(
    apiKey?.teamRestriction === "selected" || initialTeamIds.length
      ? "selectTeams"
      : "all",
  );
  const [selectedTeams, setSelectedTeams] = useState<string[]>(initialTeamIds);
  const [teamQuery, setTeamQuery] = useState("");
  const [teamMenuOpen, setTeamMenuOpen] = useState(false);
  const [teamActiveIndex, setTeamActiveIndex] = useState(0);
  const teamPickerRef = useRef<HTMLDivElement | null>(null);
  const [secret, setSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const teamOptions = useMemo(
    () =>
      data.teams.filter((team) =>
        team.name.toLowerCase().includes(teamQuery.trim().toLowerCase()),
      ),
    [data.teams, teamQuery],
  );
  const isAdmin = data.viewerRole === "admin" || data.viewerRole === "owner";
  const availableScopes = isAdmin
    ? API_KEY_SCOPES
    : API_KEY_SCOPES.filter((scope) => scope.value !== "admin");
  const scopeValues =
    permissionMode === "fullAccess"
      ? []
      : selectedScopes;
  const selectedTeamRecords = data.teams.filter((team) =>
    selectedTeams.includes(team.id),
  );
  useResetOnChange([teamOptions.length], () =>
    setTeamActiveIndex((current) =>
      teamOptions.length ? Math.min(current, teamOptions.length - 1) : 0,
    ),
  );

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented) {
        if (teamMenuOpen) {
          setTeamMenuOpen(false);
          return;
        }
        onCancel();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [onCancel, teamMenuOpen]);

  useEffect(() => {
    if (!teamMenuOpen) return;
    const handlePointerDown = (event: PointerEvent) => {
      if (
        event.target instanceof Node &&
        !teamPickerRef.current?.contains(event.target)
      ) {
        setTeamMenuOpen(false);
        setTeamQuery("");
      }
    };
    document.addEventListener("pointerdown", handlePointerDown);
    return () => document.removeEventListener("pointerdown", handlePointerDown);
  }, [teamMenuOpen]);

  const submit = async (event: React.FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (busy || secret) return;
    const trimmedName = name.trim();
    if (!trimmedName) {
      setError(p("Key name is required"));
      return;
    }
    if (trimmedName.length < 2) {
      setError(p("Key name must be at least 2 characters"));
      return;
    }
    if (
      (data.apiKeys ?? []).some(
        (item) =>
          item.id !== apiKey?.id &&
          !item.revokedAt &&
          item.creatorId === data.viewer.id &&
          item.name.trim().toLowerCase() === trimmedName.toLowerCase(),
      )
    ) {
      setError(p("An API key with this name already exists"));
      return;
    }
    if (permissionMode === "selectScope" && !scopeValues.length) {
      setError(p("Select at least one permission"));
      return;
    }
    if (teamMode === "selectTeams" && !selectedTeams.length) {
      setError(p("Select at least one team"));
      return;
    }
    setError("");
    setBusy(true);
    try {
      if (apiKey) {
        const updated = await updateAPIKey(apiKey.id, {
          name: trimmedName,
          scopes: permissionMode === "fullAccess" ? null : scopeValues,
          teamIds: teamMode === "selectTeams" ? selectedTeams : null,
          teamRestriction: teamMode === "selectTeams" ? "selected" : "all",
        });
        refreshAfterConfirmedWrite(async () => onReload().catch(() => undefined));
        toast.success(p("API key updated"));
        onSaved?.(updated);
        return;
      }
      const result = await createAPIKey({
        name: trimmedName,
        // The public API represents full access with an omitted/null scope;
        // retaining that distinction keeps the detail view and authorization
        // behavior aligned with the account security flow.
        scopes: permissionMode === "fullAccess" ? undefined : scopeValues,
        teamIds: teamMode === "selectTeams" ? selectedTeams : [],
        teamRestriction: teamMode === "selectTeams" ? "selected" : "all",
      });
      try {
        await navigator.clipboard?.writeText(result.secret);
        toast.success(p("Personal API key copied to clipboard"));
      } catch {
        // Clipboard permissions are optional; the one-time value remains
        // visible in the confirmation state so it can be copied manually.
      }
      refreshAfterConfirmedWrite(async () => onReload().catch(() => undefined));
      if (onCreated) onCreated(result.key, result.secret);
      else setSecret(result.secret);
    } catch (requestError) {
      setError(
        apiKeyErrorMessage(
          requestError,
          p,
          editing ? p("Could not update API key") : p("Could not create API key"),
        ),
      );
    } finally {
      setBusy(false);
    }
  };

  const copySecret = async () => {
    if (!secret) return;
    try {
      await navigator.clipboard.writeText(secret);
      toast.success(p("Copied"));
    } catch {
      setError(p("Could not copy API key"));
    }
  };

  return (
    <div className="personal-api-key-page">
      <nav className="personal-api-key-breadcrumb" aria-label={p("Breadcrumb")}>
        <button type="button" onClick={onCancel}>
          <ChevronDown aria-hidden="true" />
          {p("Security settings")}
        </button>
      </nav>
      <header className="personal-api-key-header">
        <h1>
          {secret
            ? p("API key created")
            : editing
              ? p("Edit API key")
              : p("Create API key")}
        </h1>
        <p>
          {secret
            ? p("This secret is shown once. Store it somewhere safe before leaving this page.")
            : p("When using the API key all actions are attributed to you as an individual")}
        </p>
      </header>
      <section className="personal-api-key-card">
        {secret ? (
          <div className="personal-api-key-secret">
            <div className="personal-api-key-secret-warning" role="status">
              <CircleAlert aria-hidden="true" />
              <span>{p("Copy this key now. It will not be shown again.")}</span>
            </div>
            <label>
              {p("API key")}
              <div className="personal-api-key-secret-input">
                <input readOnly value={secret} aria-label={p("API key")} />
                <button type="button" onClick={() => void copySecret()} aria-label={p("Copy") }>
                  <Clipboard aria-hidden="true" />
                </button>
              </div>
            </label>
            <footer>
              <button type="button" className="personal-api-key-button primary" onClick={onCancel}>
                {p("Done")}
              </button>
            </footer>
          </div>
        ) : (
          <form onSubmit={(event) => void submit(event)}>
            <label className="personal-api-key-field">
              <span>{p("Key name")}</span>
              <input
                id="label"
                autoFocus
                autoComplete="off"
                maxLength={40}
                value={name}
                onChange={(event) => {
                  setName(event.target.value);
                  if (error) setError("");
                }}
                placeholder={p("A descriptive name for this API key…")}
                aria-label={p("Key name")}
              />
            </label>
            <fieldset className="personal-api-key-fieldset">
              <legend>{p("Permissions")}</legend>
              <p>{p("Only enable the minimum permissions required for your use case")}</p>
              <label className="personal-api-key-radio">
                <input
                  type="radio"
                  name="api-key-permission-mode"
                  value="fullAccess"
                  checked={permissionMode === "fullAccess"}
                  onChange={() => {
                    setPermissionMode("fullAccess");
                    setSelectedScopes([]);
                  }}
                />
                <span>{p("Full access")}</span>
              </label>
              <label className="personal-api-key-radio">
                <input
                  type="radio"
                  name="api-key-permission-mode"
                  value="selectScope"
                  checked={permissionMode === "selectScope"}
                  onChange={() => setPermissionMode("selectScope")}
                />
                <span>{p("Only select permissions…")}</span>
              </label>
              {permissionMode === "selectScope" && (
                <div className="personal-api-key-scope-list">
                  {availableScopes.map((scope) => (
                    <label className="personal-api-key-scope" key={scope.value}>
                      <input
                        id={`scope-${scope.value === "create_issues" ? "issues:create" : scope.value === "create_comments" ? "comments:create" : scope.value}`}
                        type="checkbox"
                        checked={
                          selectedScopes.includes(scope.value) ||
                          (selectedScopes.includes("write") &&
                            (scope.value === "create_issues" ||
                              scope.value === "create_comments"))
                        }
                        disabled={
                          selectedScopes.includes("write") &&
                            (scope.value === "create_issues" ||
                              scope.value === "create_comments")
                        }
                        onChange={(event) => {
                          if (scope.value === "write") {
                            setSelectedScopes((current) =>
                              event.target.checked
                                ? [
                                    ...current.filter(
                                      (value) =>
                                        value !== "create_issues" &&
                                        value !== "create_comments",
                                    ),
                                    "write",
                                  ]
                                : current.filter(
                                    (value) =>
                                      value !== "write" &&
                                      value !== "create_issues" &&
                                      value !== "create_comments",
                                  ),
                            );
                            return;
                          }
                          setSelectedScopes((current) =>
                            event.target.checked
                              ? [...current, scope.value]
                              : current.filter((value) => value !== scope.value),
                          );
                        }}
                      />
                      <strong>{p(scope.label)}</strong>
                      <small>{p(scope.description)}</small>
                    </label>
                  ))}
                </div>
              )}
            </fieldset>
            <fieldset className="personal-api-key-fieldset">
              <legend>{p("Team access")}</legend>
              <p>{p("Set limits around which teams can be accessed via this API key")}</p>
              <label className="personal-api-key-radio">
                <input
                  type="radio"
                  name="api-key-team-mode"
                  value="all"
                  checked={teamMode === "all"}
                  onChange={() => {
                    setTeamMode("all");
                    setSelectedTeams([]);
                    setTeamMenuOpen(false);
                  }}
                />
                <span>{p("All teams you have access to")}</span>
              </label>
              <label className="personal-api-key-radio">
                <input
                  type="radio"
                  name="api-key-team-mode"
                  value="selectTeams"
                  checked={teamMode === "selectTeams"}
                  onChange={() => setTeamMode("selectTeams")}
                />
                <span>{p("Only select teams…")}</span>
              </label>
              {teamMode === "selectTeams" && (
                <div
                  className="personal-api-key-team-picker"
                  ref={teamPickerRef}
                >
                  <div className="personal-api-key-team-control">
                    {selectedTeamRecords.map((team) => (
                      <span className="personal-api-key-team-chip" key={team.id}>
                        <TeamIcon team={team} size={14} />
                        <span data-i18n-ignore>{team.name}</span>
                        <button
                          type="button"
                          aria-label={`${p("Remove team")} ${team.name}`}
                          onMouseDown={(event) => event.preventDefault()}
                          onClick={() =>
                            setSelectedTeams((current) =>
                              current.filter((id) => id !== team.id),
                            )
                          }
                        >
                          <span aria-hidden="true">×</span>
                        </button>
                      </span>
                    ))}
                    <input
                      id="team"
                      role="combobox"
                      aria-expanded={teamMenuOpen}
                      aria-controls="api-key-team-options"
                      aria-label={p("Select teams…")}
                      placeholder={p("Select teams…")}
                      value={teamQuery}
                      onFocus={() => {
                        setTeamMenuOpen(true);
                        setTeamActiveIndex(0);
                      }}
                      aria-activedescendant={
                        teamMenuOpen && teamOptions[teamActiveIndex]
                          ? `api-key-team-${teamOptions[teamActiveIndex].id}`
                          : undefined
                      }
                      onKeyDown={(event) => {
                        if (event.key === "ArrowDown") {
                          event.preventDefault();
                          if (teamMenuOpen && teamOptions.length) {
                            setTeamActiveIndex((current) =>
                              Math.min(current + 1, teamOptions.length - 1),
                            );
                          }
                          setTeamMenuOpen(true);
                        } else if (event.key === "ArrowUp") {
                          event.preventDefault();
                          if (teamMenuOpen && teamOptions.length) {
                            setTeamActiveIndex((current) => Math.max(current - 1, 0));
                          }
                          setTeamMenuOpen(true);
                        } else if (event.key === "Home") {
                          event.preventDefault();
                          setTeamActiveIndex(0);
                        } else if (event.key === "End") {
                          event.preventDefault();
                          setTeamActiveIndex(Math.max(teamOptions.length - 1, 0));
                        } else if (
                          event.key === "Enter" &&
                          teamMenuOpen &&
                          teamOptions[teamActiveIndex]
                        ) {
                          event.preventDefault();
                          const first = teamOptions[teamActiveIndex];
                          setSelectedTeams((current) =>
                            current.includes(first.id)
                              ? current.filter((id) => id !== first.id)
                              : [...current, first.id],
                          );
                          setTeamQuery("");
                        } else if (
                          event.key === "Backspace" &&
                          !teamQuery &&
                          selectedTeams.length
                        ) {
                          setSelectedTeams((current) => current.slice(0, -1));
                        } else if (event.key === "Escape") {
                          event.preventDefault();
                          setTeamMenuOpen(false);
                          setTeamQuery("");
                        }
                      }}
                      onChange={(event) => {
                        setTeamQuery(event.target.value);
                        setTeamMenuOpen(true);
                      }}
                    />
                    <button
                      type="button"
                      aria-label={p("Toggle menu")}
                      onClick={() => setTeamMenuOpen((open) => !open)}
                    >
                      <ChevronDown aria-hidden="true" />
                    </button>
                  </div>
                  {teamMenuOpen && (
                    <div
                      id="api-key-team-options"
                      className="personal-api-key-team-menu"
                      role="listbox"
                    >
                      {teamOptions.length ? (
                        teamOptions.map((team, index) => {
                          const checked = selectedTeams.includes(team.id);
                          return (
                            <button
                              type="button"
                              role="option"
                              id={`api-key-team-${team.id}`}
                              aria-selected={checked}
                              data-highlighted={index === teamActiveIndex || undefined}
                              key={team.id}
                              onMouseDown={(event) => event.preventDefault()}
                              onPointerMove={() => setTeamActiveIndex(index)}
                              onClick={() => {
                                setSelectedTeams((current) =>
                                  checked
                                    ? current.filter((id) => id !== team.id)
                                    : [...current, team.id],
                                );
                                setTeamQuery("");
                              }}
                            >
                              <TeamIcon team={team} size={14} /><span data-i18n-ignore>{team.name}</span>
                              {checked && <Check aria-hidden="true" />}
                            </button>
                          );
                        })
                      ) : (
                        <span className="personal-api-key-team-empty">{p("No teams found")}</span>
                      )}
                    </div>
                  )}
                </div>
              )}
            </fieldset>
            {error && (
              <p className="personal-api-key-error" role="alert">
                {error}
              </p>
            )}
            <footer className="personal-api-key-footer">
              <button type="button" className="personal-api-key-button" onClick={onCancel}>
                {p("Cancel")}
              </button>
              <button
                type="submit"
                className="personal-api-key-button primary"
                disabled={busy}
                aria-busy={busy}
              >
                {busy && <GridLoader />}
                {editing ? p("Save") : p("Create")}
              </button>
            </footer>
          </form>
        )}
      </section>
    </div>
  );
}

type APIKeyDetailPageProps = {
  data: BootstrapData;
  apiKey: APIKey;
  onBack: () => void;
  onEdit?: () => void;
  onReload: () => Promise<void>;
  p: PersonalTranslate;
};

function APIKeyDetailPage({
  data,
  apiKey,
  onBack,
  onEdit,
  onReload,
  p,
}: APIKeyDetailPageProps) {
  const { formatDate } = useI18n();
  const [current, setCurrent] = useState(() => ({
    ...apiKey,
    // Do not coerce null to []; null is full access, [] is deny-all.
    scopes: apiKey.scopes,
    teamIds: apiKey.teamIds ?? [],
  }));
  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState(apiKey.name);
  const [busy, setBusy] = useState(false);
  const [revokeOpen, setRevokeOpen] = useState(false);
  // A key just created in this session shows its secret once; the hand-off entry is dropped after it is read.
  const [newlyCreatedSecret, setNewlyCreatedSecret] = useState(() => pendingAPIKeySecrets.get(apiKey.id) ?? "");
  useResetOnChange([apiKey.id], () => {
    const key = pendingAPIKeySecrets.get(apiKey.id);
    if (key) setNewlyCreatedSecret(key);
  });
  useEffect(() => {
    pendingAPIKeySecrets.delete(apiKey.id);
  }, [apiKey.id]);
  const scopeList = current.scopes ?? [];
  const teamIdList = current.teamIds ?? [];
  const teams = data.teams.filter((team) => teamIdList.includes(team.id));
  const selectedTeamAccess =
    current.teamRestriction === "selected" || teamIdList.length > 0;
  const isFullAccess =
    current.scopes == null ||
    (scopeList.includes("write") &&
      (scopeList.includes("admin") ||
        (scopeList.includes("read") && scopeList.length === 2)));
  const scopeDescription: Record<string, string> = {
    read: "Read all workspace data available to you",
    write: "Read and write all workspace data available to you",
    create_issues: "Create and update issues",
    create_comments: "Create issue comments",
    admin: "Access admin-only API features",
  };
  const saveName = async () => {
    const next = nameDraft.trim();
    if (!next || next.length < 2 || next.length > 40 || busy) return;
    setBusy(true);
    try {
      const updated = await updateAPIKey(current.id, { name: next });
      const normalized = { ...updated, scopes: updated.scopes, teamIds: updated.teamIds ?? [] };
      setCurrent(normalized);
      setNameDraft(normalized.name);
      setEditingName(false);
      refreshAfterConfirmedWrite(async () => onReload().catch(() => undefined));
      toast.success(p("API key updated"));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : p("Could not update API key"));
    } finally {
      setBusy(false);
    }
  };
  const revoke = async () => {
    if (busy) return;
    setBusy(true);
    try {
      await revokeAPIKey(current.id);
      refreshAfterConfirmedWrite(async () => onReload().catch(() => undefined));
      setRevokeOpen(false);
      toast.success(p("API key revoked"));
      onBack();
    } catch (error) {
      toast.error(error instanceof Error ? error.message : p("Could not revoke API key"));
    } finally {
      setBusy(false);
    }
  };
  const copyNewSecret = async () => {
    if (!newlyCreatedSecret) return;
    try {
      await navigator.clipboard.writeText(newlyCreatedSecret);
      toast.success(p("Copied"));
    } catch {
      toast.error(p("Could not copy API key"));
    }
  };
  return (
    <div className="personal-api-key-page personal-api-key-detail-page">
      <nav className="personal-api-key-breadcrumb" aria-label={p("Breadcrumb")}>
        <button type="button" onClick={onBack}>
          <ChevronDown aria-hidden="true" />
          {p("Security settings")}
        </button>
      </nav>
      <header className="personal-api-key-header personal-api-key-detail-header">
        <div>
          <h1 data-i18n-ignore>{current.name}</h1>
          <p>
            {p("Created")} {formatDate(current.createdAt, { dateStyle: "medium" })}
          </p>
        </div>
        <div className="personal-api-key-detail-actions">
          <APIKeyActionsMenu
            apiKey={current}
            compact
            disabled={busy}
            onEdit={() => {
              if (onEdit) onEdit();
              else setEditingName(true);
            }}
            onRevoke={() => setRevokeOpen(true)}
            p={p}
          />
        </div>
      </header>
      <section className="personal-api-key-card personal-api-key-detail-card">
        <div className="personal-api-key-detail-row">
          <div>
            <strong>{p("Key name")}</strong>
            <span data-i18n-ignore>{current.name}</span>
          </div>
        </div>
        {newlyCreatedSecret && (
          <div className="personal-api-key-detail-row">
            <div>
              <strong>{p("API key")}</strong>
              <div className="personal-api-key-new-secret">
                <div className="personal-api-key-secret-inline">
                  <span className="personal-api-key-mono" data-i18n-ignore>
                    {newlyCreatedSecret}
                  </span>
                  <button
                    type="button"
                    aria-label={p("Copy to clipboard")}
                    onClick={() => void copyNewSecret()}
                  >
                    <Clipboard aria-hidden="true" />
                  </button>
                </div>
                <small>{p("This API key will not be visible in the future. Please copy it now.")}</small>
              </div>
            </div>
          </div>
        )}
        <div className="personal-api-key-detail-row personal-api-key-detail-column">
          <strong>{p("Permissions")}</strong>
          {isFullAccess ? (
            <span>{p("Full access")}</span>
          ) : scopeList.length ? (
            <div className="personal-api-key-scope-summary">
              {scopeList.map((scope) => (
                <div key={scope}>
                  <span>{p(scope === "create_issues" ? "Create issues" : scope === "create_comments" ? "Create comments" : scope === "admin" ? "Admin" : scope === "write" ? "Write" : "Read")}</span>
                  <small>{p(scopeDescription[scope] ?? scope)}</small>
                </div>
              ))}
            </div>
          ) : (
            <span>{p("No permissions")}</span>
          )}
        </div>
        <div className="personal-api-key-detail-row personal-api-key-detail-column">
          <strong>{p("Team access")}</strong>
          {selectedTeamAccess ? (
            <div className="personal-api-key-detail-teams">
              {teams.length ? (
                teams.map((team) => (
                  <span key={team.id} data-i18n-ignore>
                    <TeamIcon team={team} size={14} />
                    {team.name}
                  </span>
                ))
              ) : (
                <span>{p("No teams selected")}</span>
              )}
            </div>
          ) : (
            <span>{p("All teams you have access to")}</span>
          )}
        </div>
        {current.lastUsedAt && (
          <div className="personal-api-key-detail-row">
            <div><strong>{p("Last used")}</strong><span>{formatDate(current.lastUsedAt, { dateStyle: "medium", timeStyle: "short" })}</span></div>
          </div>
        )}
        {current.expiresAt && (
          <div className="personal-api-key-detail-row">
            <div><strong>{p("expires")}</strong><span>{formatDate(current.expiresAt, { dateStyle: "medium", timeStyle: "short" })}</span></div>
          </div>
        )}
      </section>
      <Dialog open={editingName} onOpenChange={setEditingName}>
        <DialogContent className="personal-dialog personal-api-key-dialog">
          <DialogTitle>{p("Edit API key")}</DialogTitle>
          <label>
            <span>{p("Key name")}</span>
            <input
              className="personal-input"
              value={nameDraft}
              maxLength={40}
              autoFocus
              onChange={(event) => setNameDraft(event.target.value)}
              onKeyDown={(event) => { if (event.key === "Enter") { event.preventDefault(); void saveName(); } }}
            />
          </label>
          <footer>
            <Action onClick={() => setEditingName(false)} disabled={busy}>{p("Cancel")}</Action>
            <Action primary onClick={() => void saveName()} disabled={busy || nameDraft.trim().length < 2}>{p("Save")}</Action>
          </footer>
        </DialogContent>
      </Dialog>
      <Dialog open={revokeOpen} onOpenChange={setRevokeOpen}>
        <DialogContent className="personal-dialog">
          <DialogTitle>{p("Revoke API key?")}</DialogTitle>
          <p>{p("Applications using this key will no longer access Flow data.")}</p>
          <footer>
            <Action onClick={() => setRevokeOpen(false)} disabled={busy}>{p("Cancel")}</Action>
            <Action danger onClick={() => void revoke()} disabled={busy}>{p("Revoke")}</Action>
          </footer>
        </DialogContent>
      </Dialog>
    </div>
  );
}

function Connections({ data, onNavigate, p }: PersonalProps) {
  const integrations = useMemo(
    () =>
      new Map(data.integrationConnections.map((item) => [item.provider, item])),
    [data.integrationConnections],
  );
  const { formatDate } = useI18n();
  const [identities, setIdentities] = useState<
    Awaited<ReturnType<typeof fetchAccountIdentities>>
  >([]);
  const [linkableProviders, setLinkableProviders] = useState<
    Array<{ id: string; name: string }>
  >([]);
  useEffect(() => {
    // SAML signs in only; OIDC providers can be linked from here.
    void fetchAuthProviders()
      .then((config) =>
        setLinkableProviders(
          config.providers.filter((item) => item.id !== "saml"),
        ),
      )
      .catch(() => setLinkableProviders([]));
  }, []);
  useEffect(() => {
    void fetchAccountIdentities()
      .then(setIdentities)
      .catch((error) =>
        toast.error(
          error instanceof Error
            ? error.message
            : p("Could not load connected accounts"),
        ),
      );
  }, [p]);
  const entries = [
    {
      provider: "slack",
      name: "Slack",
      description: p(
        "Sync your message attribution, and receive notifications in Slack",
      ),
      icon: <IntegrationBrandIcon provider="slack" size={16} />,
      available: true,
    },
  ];
  const github = integrations.get("github");
  return (
    <>
      <PersonalPageTitle
        description={p(
          "Connect your user accounts to sync attribution of your actions between apps",
        )}
      >
        {p("Connected accounts")}
      </PersonalPageTitle>
      <div className="personal-connection-list">
        {entries.map((item) => {
          const connection = integrations.get(item.provider);
          return (
            <div className="settings-card" key={item.provider}>
              <PersonalRow
                icon={item.icon}
                title={<span data-i18n-ignore>{item.name}</span>}
                description={item.description}
              >
                {!item.available ? (
                  <span className="personal-connection-soon">{p("Coming soon")}</span>
                ) : connection?.status === "connected" ? (
                  <Action onClick={() => onNavigate("integrations")}>{p("Connected")}</Action>
                ) : (
                  <ConnectAction onClick={() => onNavigate("integrations")} />
                )}
              </PersonalRow>
            </div>
          );
        })}
        <PersonalConnectionRows />
        <ChatConnectionRows data={data} />
        <CodeHostConnectionRows
          githubDescription="Review code in Flow and sync attribution of your git-related actions"
          githubOrganization={github?.config?.organization || github?.name}
        />
      </div>
      <div className="personal-connection-list personal-connection-links">
        <NavLink
          className="settings-card personal-connection-link"
          to={`${settingsPath(data.workspace.urlKey, "agents")}#mcp-connectors`}
        >
          <PersonalRow
            icon={<Globe />}
            title={p("MCP connectors")}
            description={p("Manage connectors for Flow Agent in Agent personalization")}
          >
            <ChevronRight className="personal-connection-link-chevron" aria-hidden="true" />
          </PersonalRow>
        </NavLink>
      </div>
      {(identities.length > 0 || linkableProviders.length > 0) && (
        <PersonalSection
          title={p("Sign-in identities")}
          description={p(
            "Identity provider accounts connected to your Flow profile",
          )}
        >
          {identities.map((item) => (
            <PersonalRow
              key={item.id}
              icon={<ShieldCheck />}
              title={
                <span data-i18n-ignore>{item.username || item.subject}</span>
              }
              description={
                <span>
                  <span data-i18n-ignore>
                    {item.provider.toUpperCase()} · {item.issuer}
                  </span>
                  {` · ${p("last used")} ${formatDate(item.lastLoginAt, { dateStyle: "medium" })}`}
                </span>
              }
            >
              <Action
                danger
                onClick={() =>
                  void unlinkAccountIdentity(item.id)
                    .then(() => {
                      setIdentities(current => current.filter(identity => identity.id !== item.id));
                      refreshAfterConfirmedWrite(() => fetchAccountIdentities().then(setIdentities));
                    })
                    .catch((error) =>
                      toast.error(
                        error instanceof Error
                          ? error.message
                          : p("Could not unlink identity"),
                      ),
                    )
                }
              >
                {p("Unlink")}
              </Action>
            </PersonalRow>
          ))}
          {linkableProviders
            .filter(
              (provider) =>
                !identities.some((item) => item.provider === provider.id),
            )
            .map((provider) => (
              <PersonalRow
                key={`link-${provider.id}`}
                icon={<ShieldCheck />}
                title={<span data-i18n-ignore>{provider.name}</span>}
                description={p("Link this provider to sign in to your account with it")}
              >
                <Action
                  onClick={() => {
                    window.location.assign(
                      `/api/account/identities/link/${encodeURIComponent(provider.id)}/start?workspace=${encodeURIComponent(data.workspace.urlKey)}`,
                    );
                  }}
                >
                  {p("Link")}
                </Action>
              </PersonalRow>
            ))}
        </PersonalSection>
      )}
    </>
  );
}

function Agents({ data, values, setValue, onNavigate, onReload, p }: PersonalProps) {
  const [draft, setDraft] = useState(String(values.agentInstructions || ""));
  const mcpAnchor = useRef<HTMLDivElement>(null);
  const [mcpTargeted, setMcpTargeted] = useState(() => window.location.hash === "#mcp-connectors");
  // Connected accounts links here with #mcp-connectors: bring the section into
  // view and outline it briefly.
  useEffect(() => {
    if (window.location.hash !== "#mcp-connectors") return;
    mcpAnchor.current?.scrollIntoView?.({ block: "center" });
    const timer = window.setTimeout(() => setMcpTargeted(false), 2000);
    return () => window.clearTimeout(timer);
  }, []);
  const dirty = draft !== String(values.agentInstructions || "");
  return (
    <>
      <PersonalPageTitle
        description={p("Your personal settings for Flow Agent")}
      >
        {p("Agent personalization")}
      </PersonalPageTitle>
      <PersonalSection grouped className="personal-agent-groups">
        <SettingsGroup
          title={p("Guidance")}
          description={p(
            "Provide personal instructions and context for Flow Agent when responding to conversations",
          )}
        >
          <textarea
            className="personal-agent-guidance"
            aria-label={p("AI prompt rules")}
            placeholder={p("Enter personal guidance for Flow Agent (optional)…")}
            maxLength={4000}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onBlur={() => {
              if (dirty) setValue("agentInstructions", draft);
            }}
          />
        </SettingsGroup>
        <div className="settings-card">
          <PersonalRow
            title={<label htmlFor="comment-actions-preference">{p("Enable suggested actions on comments")}</label>}
            description={p("Allow the Flow Agent to identify and suggest next steps on comment threads")}
          >
            <SettingsToggle
              id="comment-actions-preference"
              label={p("Enable suggested actions on comments")}
              checked={values.suggestedActionsOnComments !== false}
              onChange={(v) => setValue("suggestedActionsOnComments", v)}
            />
          </PersonalRow>
        </div>
        <SettingsGroup
          title={p("Skills")}
          description={p(
            "Reusable prompts auto-selected by the agent or invoked via slash commands",
          )}
        >
          <AgentSkillsList data={data} onReload={onReload} />
        </SettingsGroup>
        <div id="mcp-connectors" ref={mcpAnchor} className={`personal-mcp-anchor${mcpTargeted ? " is-targeted" : ""}`}>
        {mcpConnectorsEnabled(data.workspaceSettings) ? (
          <PersonalConnectorSettings
            viewerId={data.viewer.id}
            requireApproval={data.workspaceSettings?.allowedMcpConnectors === "approved"}
          />
        ) : (
          <SettingsGroup
            title={p("MCP connectors")}
            description={p(
              "Add MCP connectors for use with Flow Agent. Workspace admins can manage available connectors in security settings.",
            )}
          >
            <PersonalRow className="settings-row--action" title={p("Agent MCP access disabled in this workspace")}>
              {(data.viewerRole === "admin" || data.viewerRole === "owner") && (
                <Action onClick={() => onNavigate("security")}>{p("Configure")}</Action>
              )}
            </PersonalRow>
          </SettingsGroup>
        )}
        </div>
      </PersonalSection>
    </>
  );
}

function defaultNotificationPreferences(
  userId: string,
): NotificationPreferences {
  const categories = {
    assignments: true,
    statusChanges: true,
    comments: true,
    mentions: true,
    reactions: true,
    subscriptions: true,
    documents: true,
    updates: true,
    reminders: true,
    loops: true,
    integrations: true,
    customerRequests: true,
    triage: true,
    pulse: true,
  };
  return {
    userId,
    inbox: { enabled: true, categories },
    email: { enabled: true, categories: { ...categories } },
    desktop: { enabled: false, categories: { ...categories } },
    emailFormat: "digest",
    delayLowPriority: true,
    immediateUrgent: true,
    soundEnabled: true,
    updatedAt: new Date().toISOString(),
  };
}
function apiKeyPermissionsLabel(
  key: { scopes?: string[] | null },
  p: PersonalTranslate,
) {
  // Null/omitted means unrestricted; an explicit empty list means deny-all.
  if (key.scopes == null) return p("Full access");
  const scopes = key.scopes.map((scope) =>
    scope === "issues:create" || scope === "issue:create"
      ? "create_issues"
      : scope === "comments:create" || scope === "comment:create"
        ? "create_comments"
        : scope,
  );
  if (
    scopes.includes("write") &&
    (scopes.includes("admin") ||
      (scopes.includes("read") && scopes.length === 2))
  ) {
    return p("Full access");
  }
  const labels: Record<string, string> = {
    read: "Read",
    write: "Write",
    create_issues: "Create issues",
    create_comments: "Create comments",
    admin: "Admin",
  };
  return scopes.map((scope) => p(labels[scope] ?? scope)).join(", ") || p("No permissions");
}

function apiKeyErrorMessage(
  error: unknown,
  p: PersonalTranslate,
  fallback: string,
) {
  const message = error instanceof Error ? error.message : "";
  const normalized = message.toLowerCase();
  if (normalized.includes("name is required")) return p("Key name is required");
  if (normalized.includes("name must be between") || normalized.includes("at least 2")) {
    return p("Key name must be at least 2 characters");
  }
  if (normalized.includes("name already exists")) {
    return p("An API key with this name already exists");
  }
  if (normalized.includes("selected team") || normalized.includes("team access")) {
    return p("Select at least one team");
  }
  if (normalized.includes("permission") || normalized.includes("scope")) {
    return p("Select at least one permission");
  }
  return message || fallback;
}

function apiKeyTeamAccessLabel(
  key: { teamIds?: string[] | null; teamRestriction?: "all" | "selected" },
  p: PersonalTranslate,
) {
  const teamIds = key.teamIds ?? [];
  const selected =
    key.teamRestriction === "selected" ||
    (!key.teamRestriction && teamIds.length > 0);
  return selected
    ? `${teamIds.length} ${p("teams")}`
    : p("All teams you have access to");
}

function formatSecurityRelativeDate(value: string, locale: "en-US" | "zh-CN") {
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp)) return "—";
  const seconds = (timestamp - Date.now()) / 1000;
  const absolute = Math.abs(seconds);
  const units: Array<[Intl.RelativeTimeFormatUnit, number]> = [
    ["year", 31_536_000],
    ["month", 2_592_000],
    ["week", 604_800],
    ["day", 86_400],
    ["hour", 3_600],
    ["minute", 60],
    ["second", 1],
  ];
  const [unit, divisor] =
    units.find(([, size]) => absolute >= size) ?? units[units.length - 1];
  const amount = Math.round(seconds / divisor);
  return new Intl.RelativeTimeFormat(locale, { numeric: "auto" }).format(
    amount,
    unit,
  );
}

function APIKeyGlyph() {
  return (
    <svg width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
      <path
        fillRule="evenodd"
        clipRule="evenodd"
        d="M8.88988 8.41959C8.85635 8.19776 8.96598 7.9475 9.17655 8.009L9.9596 8.24531C10.2634 8.33403 10.571 8.1547 10.6468 7.84478L10.6343 7.15935C10.7101 6.84943 11.0178 6.67011 11.3215 6.75882L11.9033 7.11244C12.2071 7.20116 12.5148 7.02184 12.5905 6.71192L12.5781 6.02649C12.6538 5.71657 12.9615 5.53724 13.2653 5.62596L13.847 5.97958C14.1508 6.0683 14.4585 5.88897 14.5342 5.57905L14.9828 3.74436C15.0765 3.36133 14.7748 2.98345 14.389 3.00056L12.7791 3.07195C12.6913 3.07584 12.6064 3.10076 12.5309 3.14473L8.37023 5.56972C7.94026 5.82032 7.39892 5.7287 6.96521 5.45409C5.75524 4.68801 4.20962 4.59206 2.92533 5.34059C1.04673 6.4355 0.438645 8.92267 1.56714 10.8958C2.69563 12.869 5.13335 13.581 7.01195 12.4861C8.43802 11.6549 9.13195 10.0215 8.88988 8.41959ZM5.1402 11.7371C4.12988 11.8226 3.09688 11.3049 2.53904 10.3295C1.9812 9.35414 2.0536 8.1922 2.63206 7.35165C2.98815 6.83422 3.7149 7.04615 4.03733 7.60991L5.62128 10.3795C5.94371 10.9432 5.76213 11.6845 5.1402 11.7371Z"
      />
    </svg>
  );
}

function APIKeyActionsMenu({
  apiKey,
  compact = false,
  disabled = false,
  onEdit,
  onRevoke,
  p,
}: {
  apiKey: APIKey;
  compact?: boolean;
  disabled?: boolean;
  onEdit: () => void;
  onRevoke: () => void;
  p: PersonalTranslate;
}) {
  const [open, setOpen] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);
  const searchRef = useRef<HTMLInputElement | null>(null);
  const actions = [
    { label: p("Edit API key"), run: onEdit },
    { label: p("Revoke API key"), run: onRevoke },
  ];
  const choose = (index: number) => {
    const action = actions[index];
    if (!action) return;
    setOpen(false);
    action.run();
  };
  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger asChild>
        <button
          className={`personal-security-api-key-menu-trigger${compact ? " compact" : ""}`}
          type="button"
          aria-label={p("Open menu")}
          disabled={disabled}
        >
          <Ellipsis aria-hidden="true" />
        </button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content data-flow-motion="floating"
          className="personal-security-api-key-menu"
          side="bottom"
          align="end"
          sideOffset={compact ? 4.5 : 4}
          collisionPadding={10}
          aria-label={p("API key menu")}
          onOpenAutoFocus={(event) => {
            event.preventDefault();
            setActiveIndex(-1);
            requestAnimationFrame(() => searchRef.current?.focus());
          }}
          onKeyDown={(event) => {
            if (event.key === "ArrowDown" || event.key === "ArrowUp") {
              event.preventDefault();
              setActiveIndex((current) => {
                if (event.key === "ArrowDown") return current < 0 ? 0 : (current + 1) % actions.length;
                return current < 0 ? actions.length - 1 : (current - 1 + actions.length) % actions.length;
              });
            } else if (event.key === "Enter" && activeIndex >= 0) {
              event.preventDefault();
              choose(activeIndex);
            }
          }}
        >
          <input
            ref={searchRef}
            className="personal-security-api-key-menu-search"
            type="search"
            aria-label={p("Filter…")}
            value=""
            readOnly
          />
          <div className="personal-security-api-key-menu-list" role="listbox" aria-label={`${apiKey.name} ${p("actions")}`}>
            {actions.map((action, index) => (
              <button
                key={action.label}
                type="button"
                role="option"
                aria-selected={activeIndex === index}
                onMouseMove={() => setActiveIndex(index)}
                onClick={() => choose(index)}
              >
                {action.label}
              </button>
            ))}
          </div>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
}

function APIKeyMetadata({
  apiKey,
  data,
  formatDate,
  locale,
  p,
}: {
  apiKey: APIKey;
  data: BootstrapData;
  formatDate: (value: Date | string | number, options?: Intl.DateTimeFormatOptions) => string;
  locale: "en-US" | "zh-CN";
  p: PersonalTranslate;
}) {
  // Null/omitted means unrestricted; preserve an explicit [] as deny-all.
  const scopes = (apiKey.scopes ?? []).map((scope) =>
    scope === "issues:create" || scope === "issue:create"
      ? "create_issues"
      : scope === "comments:create" || scope === "comment:create"
        ? "create_comments"
        : scope,
  );
  const selectedTeams = data.teams.filter((team) =>
    (apiKey.teamIds ?? []).includes(team.id),
  );
  const scopeLabels: Record<string, string> = {
    read: "Read",
    write: "Write",
    create_issues: "Create issues",
    create_comments: "Create comments",
    admin: "Admin",
  };
  const scopeDescriptions: Record<string, string> = {
    read: "Read all workspace data available to you",
    write: "Read and write all workspace data available to you",
    create_issues: "Create and update issues",
    create_comments: "Create issue comments",
    admin: "Access admin-only API features",
  };
  const separator = (
    <span className="personal-security-metadata-separator" aria-hidden="true">
      ·
    </span>
  );
  const scopeText = apiKeyPermissionsLabel(apiKey, p);
  const teamText = apiKeyTeamAccessLabel(apiKey, p);
  const selectedRestriction =
    apiKey.teamRestriction === "selected" ||
    (!apiKey.teamRestriction && (apiKey.teamIds ?? []).length > 0);
  return (
    <span className="personal-security-api-key-metadata">
      <span>
        {p("Created")} {formatDate(apiKey.createdAt, { dateStyle: "medium" })}
      </span>
      {separator}
      <span>
        {apiKey.lastUsedAt
          ? `${p("Last used")} ${formatSecurityRelativeDate(apiKey.lastUsedAt, locale)}`
          : p("Never used")}
      </span>
      {separator}
      {scopes.length > 0 ? (
        <Popover.Root>
          <Popover.Trigger asChild>
            <button
              type="button"
              className="personal-security-metadata-trigger"
              aria-label={`${p("Permissions")}: ${scopeText}`}
              onPointerDown={(event) => event.stopPropagation()}
              onClick={(event) => event.stopPropagation()}
              onKeyDown={(event) => event.stopPropagation()}
            >
              <span>{scopeText}</span>
              <ChevronDown aria-hidden="true" />
            </button>
          </Popover.Trigger>
          <Popover.Portal>
            <Popover.Content data-flow-motion="floating"
              align="start"
              side="bottom"
              sideOffset={4}
              collisionPadding={8}
              className="personal-security-metadata-popover"
              aria-label={p("Permissions")}
              onPointerDown={(event) => event.stopPropagation()}
            >
              <strong>{p("Permissions")}</strong>
              <div className="personal-security-metadata-list">
                {scopes.map((scope) => (
                  <div key={scope}>
                    <span>{p(scopeLabels[scope] ?? scope)}</span>
                    <small>{p(scopeDescriptions[scope] ?? scope)}</small>
                  </div>
                ))}
              </div>
            </Popover.Content>
          </Popover.Portal>
        </Popover.Root>
      ) : (
        <span>{scopeText}</span>
      )}
      {separator}
      {selectedRestriction && selectedTeams.length > 0 ? (
        <Popover.Root>
          <Popover.Trigger asChild>
            <button
              type="button"
              className="personal-security-metadata-trigger"
              aria-label={`${p("Teams")}: ${teamText}`}
              onPointerDown={(event) => event.stopPropagation()}
              onClick={(event) => event.stopPropagation()}
              onKeyDown={(event) => event.stopPropagation()}
            >
              <span>{teamText}</span>
              <ChevronDown aria-hidden="true" />
            </button>
          </Popover.Trigger>
          <Popover.Portal>
            <Popover.Content data-flow-motion="floating"
              align="start"
              side="bottom"
              sideOffset={4}
              collisionPadding={8}
              className="personal-security-metadata-popover"
              aria-label={p("Teams")}
              onPointerDown={(event) => event.stopPropagation()}
            >
              <strong>{p("Teams")}</strong>
              <div className="personal-security-metadata-list">
                {selectedTeams.map((team) => (
                  <div className="personal-security-metadata-team" key={team.id}>
                    <TeamIcon team={team} size={14} />
                    <span data-i18n-ignore>{team.name}</span>
                  </div>
                ))}
              </div>
            </Popover.Content>
          </Popover.Portal>
        </Popover.Root>
      ) : (
        <span>{teamText}</span>
      )}
      {apiKey.expiresAt && (
        <>
          {separator}
          <span>
            {p("expires")} {formatDate(apiKey.expiresAt, { dateStyle: "medium" })}
          </span>
        </>
      )}
    </span>
  );
}

function BrowserSessionIcon({ browserType }: { browserType?: string }) {
  if (browserType === "Microsoft Edge") return <Monitor aria-hidden="true" />;
  // Use a fixed 16px viewport so browser icons align with the session rows.
  return (
    <svg className="personal-browser-icon" aria-hidden="true" viewBox="0 0 16 16">
      <path d="M8 11.5724C7.3 11.5724 6.64829 11.3793 6.06896 10.9931C5.48965 10.6069 5.05516 10.1241 4.76551 9.5207L1.86896 4.5C1.26551 5.5862 1 6.76896 1 8C1 9.76206 1.5793 11.2828 2.7138 12.5862C3.84829 13.8897 5.27241 14.6621 6.96209 14.9276L8.98968 11.4034C8.79655 11.4759 8.43449 11.5724 8 11.5724Z" />
      <path d="M5.80345 5.10345C6.45516 4.59655 7.1793 4.3793 8 4.3793H14.0103C13.3828 3.31725 12.5379 2.54481 11.4759 1.94136C10.4138 1.3138 9.25516 1 8 1C6.9138 1 5.87586 1.24139 4.93449 1.7C3.99313 2.15861 3.1 2.83449 2.47241 3.70345L4.5 7.03449C4.6931 6.26206 5.15171 5.61035 5.80345 5.10345Z" />
      <path d="M14.469 5.36896H10.4138C11.1138 6.06896 11.5966 6.9862 11.5966 8C11.5966 8.74829 11.3793 9.42414 10.969 10.0517L8.07241 15C9.97931 14.9759 11.6207 14.3 12.9724 12.9241C14.3241 11.5483 15 9.9069 15 8C15 7.1069 14.8552 6.16551 14.469 5.36896Z" />
      <path d="M8 5.34484C9.44829 5.34484 10.6552 6.55174 10.6552 8C10.6552 9.44826 9.44829 10.6552 8 10.6552C6.55171 10.6552 5.34484 9.44829 5.34484 8C5.34484 6.55171 6.55171 5.34484 8 5.34484Z" />
    </svg>
  );
}

function localizedOptions(
  p: PersonalTranslate,
  values: string[],
): SettingsSelectOption[] {
  return values.map((value) => ({
    value,
    label: p(value),
    entityName: isBusinessName(value),
  }));
}
/** Options whose label ends in a parenthesised note, e.g. "Flow Agent (default)": the note is dimmed in the trigger. */
function localizedOptionsWithNote(
  p: PersonalTranslate,
  values: string[],
): SettingsSelectOption[] {
  return values.map((value) => {
    const text = p(value);
    const match = /^(.*?)\s*([(（][^)）]*[)）])$/.exec(text);
    return {
      value,
      label: match ? match[1] : text,
      suffix: match?.[2],
      entityName: isBusinessName(value),
    };
  });
}
function isBusinessName(value: string) {
  return /Flow|GitHub|GitLab|Slack|Notion|Google Calendar|MCP/.test(value);
}
