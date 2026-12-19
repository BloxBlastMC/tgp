import { type QueryClient, useQuery } from '@tanstack/react-query'
import {
  createRootRouteWithContext,
  createRoute,
  createRouter,
  lazyRouteComponent,
  Outlet,
  redirect,
  useRouter,
  type ErrorComponentProps,
} from '@tanstack/react-router'
import { FileQuestion, Menu as MenuIcon, RefreshCw } from 'lucide-react'
import { useCallback, useState } from 'react'
import { metaQuery, sessionQuery } from '../api/queries'
import { CommandPalette, shortcutGroups } from '../components/CommandPalette'
import { EmptyState, Page } from '../components/Page'
import { Sidebar } from '../components/Sidebar'
import { Button, ButtonLink, Dialog, ErrorState, IconButton, Kbd, PageSkeleton } from '../components/ui'
import { modKey, useCommands } from '../lib/commands'
import { HomePage } from '../pages/home/HomePage'
import { LoginPage } from '../pages/LoginPage'
import { RepoLayout } from '../pages/repos/RepoLayout'
import { validateCommits, validateRefPath } from '../pages/repos/search'
import { validateGlobalIssues, validateMilestones } from '../pages/issues/search'
import { validateGlobalPulls, validatePull, validatePullList } from '../pages/pulls/search'
import { validateCaches, validateGlobalRuns } from '../pages/ci/search'
import { validatePackageImage } from '../pages/packages/search'
import { validateReleases } from '../pages/releases/search'
import { validateIssueList } from '../lib/issues'
import { validateRunList, validateRunPage } from '../lib/ci'
import { isChunkLoadError } from '../lib/chunks'

// Everything but the login page, home page, the shell and the repository
// layout loads on demand, each page (or group of related pages) in its own
// chunk. Search-param validators live in small separate modules so importing
// them here doesn't pull the pages back into the main bundle.
const SetupPage = lazyRouteComponent(() => import('../pages/SetupPage'), 'SetupPage')
const ChangePasswordPage = lazyRouteComponent(() => import('../pages/ChangePasswordPage'), 'ChangePasswordPage')
const SettingsPage = lazyRouteComponent(() => import('../pages/settings/SettingsPage'), 'SettingsPage')

const ReposPage = lazyRouteComponent(() => import('../pages/repos/ReposPage'), 'ReposPage')
const CodePage = lazyRouteComponent(() => import('../pages/repos/CodePage'), 'CodePage')
const BlobPage = lazyRouteComponent(() => import('../pages/repos/BlobPage'), 'BlobPage')
const BlamePage = lazyRouteComponent(() => import('../pages/repos/BlamePage'), 'BlamePage')
const CommitsPage = lazyRouteComponent(() => import('../pages/repos/CommitsPage'), 'CommitsPage')
const CommitPage = lazyRouteComponent(() => import('../pages/repos/CommitPage'), 'CommitPage')
const BranchesPage = lazyRouteComponent(() => import('../pages/repos/BranchesPage'), 'BranchesPage')
const repoSettings = () => import('../pages/repos/RepoSettingsPage')
const RepoSettingsPage = lazyRouteComponent(repoSettings, 'RepoSettingsPage')
const RepoProtectionPage = lazyRouteComponent(repoSettings, 'RepoProtectionPage')
const RepoSecretsPage = lazyRouteComponent(repoSettings, 'RepoSecretsPage')
const RepoAccessPage = lazyRouteComponent(repoSettings, 'RepoAccessPage')
const RepoDangerPage = lazyRouteComponent(repoSettings, 'RepoDangerPage')

const GlobalIssuesPage = lazyRouteComponent(() => import('../pages/issues/GlobalIssuesPage'), 'GlobalIssuesPage')
const RepoIssuesPage = lazyRouteComponent(() => import('../pages/issues/RepoIssuesPage'), 'RepoIssuesPage')
const NewIssuePage = lazyRouteComponent(() => import('../pages/issues/NewIssuePage'), 'NewIssuePage')
const IssuePage = lazyRouteComponent(() => import('../pages/issues/IssuePage'), 'IssuePage')
const LabelsPage = lazyRouteComponent(() => import('../pages/issues/LabelsPage'), 'LabelsPage')
const MilestonesPage = lazyRouteComponent(() => import('../pages/issues/MilestonesPage'), 'MilestonesPage')

const GlobalPullsPage = lazyRouteComponent(() => import('../pages/pulls/GlobalPullsPage'), 'GlobalPullsPage')
const RepoPullsPage = lazyRouteComponent(() => import('../pages/pulls/RepoPullsPage'), 'RepoPullsPage')
const PullPage = lazyRouteComponent(() => import('../pages/pulls/PullPage'), 'PullPage')
const ComparePage = lazyRouteComponent(() => import('../pages/pulls/ComparePage'), 'ComparePage')

const GlobalRunsPage = lazyRouteComponent(() => import('../pages/ci/GlobalRunsPage'), 'GlobalRunsPage')
const RepoRunsPage = lazyRouteComponent(() => import('../pages/ci/RepoRunsPage'), 'RepoRunsPage')
const RunPage = lazyRouteComponent(() => import('../pages/ci/RunPage'), 'RunPage')
const CachesPage = lazyRouteComponent(() => import('../pages/ci/CachesPage'), 'CachesPage')

const PackagesPage = lazyRouteComponent(() => import('../pages/packages/PackagesPage'), 'PackagesPage')
const PackageImagePage = lazyRouteComponent(() => import('../pages/packages/PackageImagePage'), 'PackageImagePage')

const releasesPages = () => import('../pages/releases/ReleasesPage')
const ReleasesPage = lazyRouteComponent(releasesPages, 'ReleasesPage')
const ReleaseDetailPage = lazyRouteComponent(releasesPages, 'ReleaseDetailPage')
const releaseForm = () => import('../pages/releases/ReleaseFormPage')
const NewReleasePage = lazyRouteComponent(releaseForm, 'NewReleasePage')
const EditReleasePage = lazyRouteComponent(releaseForm, 'EditReleasePage')

const webhookPages = () => import('../pages/webhooks/WebhookPages')
const RepoWebhooksPage = lazyRouteComponent(webhookPages, 'RepoWebhooksPage')
const RepoNewWebhookPage = lazyRouteComponent(webhookPages, 'RepoNewWebhookPage')
const RepoWebhookPage = lazyRouteComponent(webhookPages, 'RepoWebhookPage')
const AdminWebhooksPage = lazyRouteComponent(webhookPages, 'AdminWebhooksPage')
const AdminNewWebhookPage = lazyRouteComponent(webhookPages, 'AdminNewWebhookPage')
const AdminWebhookPage = lazyRouteComponent(webhookPages, 'AdminWebhookPage')

const AdminLayout = lazyRouteComponent(() => import('../pages/admin/AdminLayout'), 'AdminLayout')
const AdminUsersPage = lazyRouteComponent(() => import('../pages/admin/AdminUsersPage'), 'AdminUsersPage')
const AdminHealthPage = lazyRouteComponent(() => import('../pages/admin/AdminHealthPage'), 'AdminHealthPage')
const AdminOrgPage = lazyRouteComponent(() => import('../pages/admin/AdminOrgPage'), 'AdminOrgPage')
const AdminRunnersPage = lazyRouteComponent(() => import('../pages/admin/AdminRunnersPage'), 'AdminRunnersPage')
const AdminCIPage = lazyRouteComponent(() => import('../pages/admin/AdminCIPage'), 'AdminCIPage')
const AdminRegistryPage = lazyRouteComponent(() => import('../pages/admin/AdminRegistryPage'), 'AdminRegistryPage')
const AdminAuditPage = lazyRouteComponent(() => import('../pages/admin/AdminAuditPage'), 'AdminAuditPage')

type RouterContext = { queryClient: QueryClient }

function ShortcutsDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  return (
    <Dialog open={open} onClose={onClose} title="Keyboard shortcuts" width="max-w-lg">
      <div className="grid gap-5 sm:grid-cols-2">
        {shortcutGroups.map((g) => (
          <div key={g.title} className={g.title === 'Go to' ? 'sm:row-span-2' : ''}>
            <h3 className="mb-2 text-xs font-semibold tracking-wide text-fg-faint uppercase">{g.title}</h3>
            <ul className="flex flex-col gap-1.5">
              {g.items.map((it) => (
                <li key={it.label} className="flex items-center justify-between gap-3">
                  <span className="text-fg-muted">{it.label}</span>
                  <span className="flex shrink-0 gap-0.5">
                    {it.keys.map((k) => (
                      <Kbd key={k}>{k === 'Ctrl' ? modKey() : k}</Kbd>
                    ))}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        ))}
      </div>
    </Dialog>
  )
}

function NotFoundPage() {
  return (
    <Page title="Not found">
      <EmptyState
        icon={<FileQuestion size={20} />}
        title="Page not found"
        action={
          <ButtonLink to="/" variant="secondary">
            Go home
          </ButtonLink>
        }
      >
        That page doesn't exist or has moved.
      </EmptyState>
    </Page>
  )
}

/**
 * Shown in place of a route that failed to load or render. A failed code
 * chunk almost always means tgp was redeployed since the tab was opened, so
 * offer a reload rather than a retry that would fail the same way.
 */
function RouteError({ error, reset }: ErrorComponentProps) {
  const router = useRouter()
  if (isChunkLoadError(error))
    return (
      <Page title="Update available">
        <EmptyState
          icon={<RefreshCw size={20} />}
          title="tgp has been updated"
          action={
            <Button variant="primary" onClick={() => window.location.reload()}>
              Reload
            </Button>
          }
        >
          Reload the page to get the latest version.
        </EmptyState>
      </Page>
    )
  return (
    <Page title="Something went wrong">
      <ErrorState
        className="p-0"
        error={error}
        action={
          <Button
            size="sm"
            onClick={() => {
              reset()
              void router.invalidate()
            }}
          >
            Retry
          </Button>
        }
      />
    </Page>
  )
}

/** Below 768px the sidebar is a drawer; this bar opens it. */
function MobileTopBar({ onOpen }: { onOpen: () => void }) {
  const meta = useQuery(metaQuery)
  return (
    <div className="flex h-12 shrink-0 items-center gap-2 border-b border-border bg-bg-sidebar px-3 md:hidden">
      <IconButton label="Open navigation" onClick={onOpen}>
        <MenuIcon size={16} />
      </IconButton>
      <img src={meta.data?.has_logo ? '/api/v1/org/logo' : '/favicon.svg'} alt="" className="size-6 shrink-0 rounded-md object-cover" />
      <span className="truncate font-semibold tracking-tight">{meta.data?.org_name || 'tgp'}</span>
    </div>
  )
}

function AppLayout() {
  const session = useQuery(sessionQuery)
  const [drawerOpen, setDrawerOpen] = useState(false)
  const closeDrawer = useCallback(() => setDrawerOpen(false), [])
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [helpOpen, setHelpOpen] = useState(false)
  const openShortcuts = useCallback(() => setHelpOpen(true), [])
  const commands = useCommands(session.data, { openShortcuts })
  return (
    <div className="flex h-full">
      <Sidebar openPalette={() => setPaletteOpen(true)} openShortcuts={openShortcuts} mobileOpen={drawerOpen} onCloseMobile={closeDrawer} />
      <main className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-bg">
        <MobileTopBar onOpen={() => setDrawerOpen(true)} />
        <Outlet />
      </main>
      <CommandPalette commands={commands} open={paletteOpen} setOpen={setPaletteOpen} onHelp={openShortcuts} />
      <ShortcutsDialog open={helpOpen} onClose={() => setHelpOpen(false)} />
    </div>
  )
}

const rootRoute = createRootRouteWithContext<RouterContext>()({
  component: Outlet,
  notFoundComponent: NotFoundPage,
  // Failures before the shell renders (e.g. loading the session).
  errorComponent: RouteError,
})

const setupRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/setup',
  beforeLoad: async ({ context }) => {
    const meta = await context.queryClient.ensureQueryData(metaQuery)
    if (!meta.setup_required) throw redirect({ to: '/' })
  },
  component: SetupPage,
})

const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/login',
  validateSearch: (s: Record<string, unknown>): { next?: string } => (typeof s.next === 'string' ? { next: s.next } : {}),
  beforeLoad: async ({ context }) => {
    const meta = await context.queryClient.ensureQueryData(metaQuery)
    if (meta.setup_required) throw redirect({ to: '/setup' })
    const session = await context.queryClient.ensureQueryData(sessionQuery)
    if (session) throw redirect({ to: session.must_change_password ? '/change-password' : '/' })
  },
  component: LoginPage,
})

const changePasswordRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/change-password',
  beforeLoad: async ({ context }) => {
    const session = await context.queryClient.ensureQueryData(sessionQuery)
    if (!session) throw redirect({ to: '/login' })
  },
  component: ChangePasswordPage,
})

/** Everything inside the app shell requires a fully set-up, logged-in user. */
const appRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: 'app',
  beforeLoad: async ({ context, location }) => {
    const meta = await context.queryClient.ensureQueryData(metaQuery)
    if (meta.setup_required) throw redirect({ to: '/setup' })
    const session = await context.queryClient.ensureQueryData(sessionQuery)
    if (!session) throw redirect({ to: '/login', search: location.href === '/' ? {} : { next: location.href } })
    if (session.must_change_password) throw redirect({ to: '/change-password' })
    return { session }
  },
  component: AppLayout,
  // Signed-in users keep the sidebar on unknown pages.
  notFoundComponent: NotFoundPage,
})

const adminRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/admin',
  beforeLoad: ({ context }) => {
    if (context.session.user.role !== 'admin') throw redirect({ to: '/' })
  },
  component: AdminLayout,
})

const adminIndexRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: '/',
  beforeLoad: () => {
    throw redirect({ to: '/admin/users' })
  },
})

const repoRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$repo',
  component: RepoLayout,
})

const repoRoutes = [
  createRoute({ getParentRoute: () => repoRoute, path: '/', validateSearch: validateRefPath, component: CodePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/blob', validateSearch: validateRefPath, component: BlobPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/blame', validateSearch: validateRefPath, component: BlamePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/commits', validateSearch: validateCommits, component: CommitsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/commit/$sha', component: CommitPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/branches', component: BranchesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/issues', validateSearch: validateIssueList, component: RepoIssuesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/issues/new', component: NewIssuePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/issues/$number', component: IssuePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/labels', component: LabelsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/milestones', validateSearch: validateMilestones, component: MilestonesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/pulls', validateSearch: validatePullList, component: RepoPullsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/pulls/$number', validateSearch: validatePull, component: PullPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/compare/$', component: ComparePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/ci', validateSearch: validateRunList, component: RepoRunsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/ci/runs/$number', validateSearch: validateRunPage, component: RunPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/ci/caches', validateSearch: validateCaches, component: CachesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/packages', component: PackagesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/packages/image', validateSearch: validatePackageImage, component: PackageImagePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/releases', validateSearch: validateReleases, component: ReleasesPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/releases/new', component: NewReleasePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/releases/edit/$id', component: EditReleasePage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/releases/tag/$', component: ReleaseDetailPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings', component: RepoSettingsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/protection', component: RepoProtectionPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/secrets', component: RepoSecretsPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/access', component: RepoAccessPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/danger', component: RepoDangerPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/webhooks', component: RepoWebhooksPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/webhooks/new', component: RepoNewWebhookPage }),
  createRoute({ getParentRoute: () => repoRoute, path: '/settings/webhooks/$id', component: RepoWebhookPage }),
]

const routeTree = rootRoute.addChildren([
  setupRoute,
  loginRoute,
  changePasswordRoute,
  appRoute.addChildren([
    createRoute({ getParentRoute: () => appRoute, path: '/', component: HomePage }),
    createRoute({ getParentRoute: () => appRoute, path: '/repos', component: ReposPage }),
    repoRoute.addChildren(repoRoutes),
    createRoute({ getParentRoute: () => appRoute, path: '/pulls', validateSearch: validateGlobalPulls, component: GlobalPullsPage }),
    createRoute({ getParentRoute: () => appRoute, path: '/issues', validateSearch: validateGlobalIssues, component: GlobalIssuesPage }),
    createRoute({ getParentRoute: () => appRoute, path: '/ci', validateSearch: validateGlobalRuns, component: GlobalRunsPage }),
    createRoute({ getParentRoute: () => appRoute, path: '/settings', component: SettingsPage }),
    adminRoute.addChildren([
      adminIndexRoute,
      createRoute({ getParentRoute: () => adminRoute, path: '/users', component: AdminUsersPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/health', component: AdminHealthPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/org', component: AdminOrgPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/runners', component: AdminRunnersPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/ci', component: AdminCIPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/registry', component: AdminRegistryPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/webhooks', component: AdminWebhooksPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/webhooks/new', component: AdminNewWebhookPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/webhooks/$id', component: AdminWebhookPage }),
      createRoute({ getParentRoute: () => adminRoute, path: '/audit', component: AdminAuditPage }),
    ]),
  ]),
])

export function makeRouter(queryClient: QueryClient) {
  return createRouter({
    routeTree,
    context: { queryClient },
    defaultPreload: 'intent',
    defaultPreloadStaleTime: 0,
    defaultErrorComponent: RouteError,
    // Shown if a page's code (or its route checks) takes a while to load.
    defaultPendingComponent: () => <PageSkeleton />,
  })
}

declare module '@tanstack/react-router' {
  interface Register {
    router: ReturnType<typeof makeRouter>
  }
}
