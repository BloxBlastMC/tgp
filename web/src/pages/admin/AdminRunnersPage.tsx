import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { AlertTriangle, Cpu, FolderGit2, Hourglass, Info, Layers, MoreHorizontal, Pencil, Play, Plus, Power, PowerOff, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { api, errorMessage, unwrap, type Runner, type Schemas } from '../../api/client'
import { runnersQuery } from '../../api/queries'
import { runnerRepoAccess } from '../../lib/ci'
import { Container, SubHeader } from '../../components/Page'
import { RepoAccessPicker } from '../../components/RepoAccessPicker'
import {
  Alert,
  Badge,
  Button,
  Card,
  Checkbox,
  DataTable,
  Dialog,
  EmptyState,
  ErrorState,
  Field,
  IconButton,
  Input,
  Menu,
  MenuItem,
  MenuSeparator,
  Meter,
  SecretValue,
  StatCard,
  Time,
  Tooltip,
  useConfirm,
  useToast,
  type Column,
} from '../../components/ui'

const statusTone = { online: 'success', offline: 'neutral', disabled: 'warning' } as const

function Load({ label, value }: { label: string; value?: number | null }) {
  if (value == null) return <span className="text-xs text-fg-faint">{label} —</span>
  return (
    <span className="flex items-center gap-2 text-xs text-fg-muted" title={`${label} ${value.toFixed(0)}%`}>
      <span className="w-12">{label}</span>
      <Meter value={value} label={label} size="sm" className="w-20" />
      <span className="w-8 tabular-nums">{value.toFixed(0)}%</span>
    </span>
  )
}

export function AdminRunnersPage() {
  const runners = useQuery(runnersQuery)
  const qc = useQueryClient()
  const confirm = useConfirm()
  const toast = useToast()
  const [token, setToken] = useState<Schemas['RunnerRegistrationToken'] | null>(null)
  const [renaming, setRenaming] = useState<Runner | null>(null)
  const [restricting, setRestricting] = useState<Runner | null>(null)
  const refresh = () => void qc.invalidateQueries({ queryKey: runnersQuery.queryKey })
  const create = useMutation({
    mutationFn: () => unwrap(api.POST('/admin/runners/registration-tokens', { body: { expires_in_hours: 24 } })),
    onSuccess: setToken,
  })
  const update = useMutation({
    mutationFn: ({ id, ...body }: { id: number; disabled?: boolean; name?: string; repos?: string[]; all_repos?: boolean }) =>
      unwrap(api.PATCH('/admin/runners/{id}', { params: { path: { id } }, body })),
    onSuccess: (r, v) => {
      if (v.disabled !== undefined) toast.success(v.disabled ? `Disabled ${r.name}` : `Enabled ${r.name}`)
      else if (v.name) toast.success(`Renamed to ${r.name}`)
      else if (v.repos || v.all_repos) toast.success(r.all_repos ? `${r.name} runs jobs of all repositories` : `${r.name} runs jobs of ${r.repos.join(', ')}`)
      refresh()
    },
  })
  const remove = useMutation({
    mutationFn: (id: number) => unwrap(api.DELETE('/admin/runners/{id}', { params: { path: { id } } })),
    onSuccess: () => {
      toast.success('Runner removed')
      refresh()
    },
  })
  const err = create.error ?? update.error ?? remove.error
  const list = runners.data?.runners ?? []
  const online = list.filter((r) => r.status === 'online').length
  const slots = list.reduce((n, r) => n + (r.status === 'online' ? r.capacity : 0), 0)

  const columns: Column<Runner>[] = [
    {
      id: 'name',
      header: 'Runner',
      sortValue: (r) => r.name.toLowerCase(),
      cell: (r) => (
        <div className="py-1">
          <div className="flex items-center gap-2">
            <span className="font-medium">{r.name}</span>
            <Badge tone={statusTone[r.status]}>{r.status}</Badge>
            {r.overloaded && <Badge tone="danger">overloaded</Badge>}
            {r.host_mode && r.host_mode !== 'off' && (
              <Tooltip
                content={
                  r.host_mode === 'all'
                    ? 'Runs jobs that set container: none directly on this machine, for every run including pull requests.'
                    : 'Runs jobs that set container: none directly on this machine, only for trusted runs: pushes to the default branch, manual dispatches and releases.'
                }
              >
                <span tabIndex={0} className="inline-flex items-center gap-1 rounded-md focus-visible:outline-2 focus-visible:outline-accent">
                  <Badge tone="warning">host jobs: {r.host_mode}</Badge>
                  <Info size={12} className="text-fg-faint" aria-hidden />
                </span>
              </Tooltip>
            )}
          </div>
          <div className="mt-1 flex flex-wrap items-center gap-1 text-xs text-fg-faint">
            {r.labels.map((l) => (
              <Badge key={l} className="font-mono">
                {l}
              </Badge>
            ))}
            <span>
              {r.os}/{r.arch} · {r.version}
            </span>
          </div>
        </div>
      ),
    },
    {
      id: 'repos',
      header: 'Repositories',
      cell: (r) => <RunnerRepos runner={r} />,
    },
    {
      id: 'jobs',
      header: 'Jobs',
      sortValue: (r) => r.busy,
      cell: (r) => (
        <div className="py-1">
          <div className="tabular-nums">
            {r.busy} / {r.capacity}
          </div>
          {r.jobs.map((j) => (
            <Link key={j.id} to="/$repo/ci/runs/$number" params={{ repo: j.repo, number: String(j.run_number) }} search={{ job: j.id }} className="block max-w-56 truncate text-sm text-fg-muted hover:text-accent">
              {j.repo} #{j.run_number} · {j.name}
            </Link>
          ))}
        </div>
      ),
    },
    {
      id: 'load',
      header: 'Load',
      cell: (r) => (
        <div className="flex flex-col gap-1 py-1">
          <Load label="CPU" value={r.cpu_percent} />
          <Load label="Memory" value={r.memory_percent} />
        </div>
      ),
    },
    { id: 'seen', header: 'Last seen', sortValue: (r) => r.last_seen_at ?? '', cell: (r) => <span className="text-sm text-fg-muted"><Time iso={r.last_seen_at} /></span> },
    {
      id: 'actions',
      header: <span className="sr-only">Actions</span>,
      align: 'right',
      cell: (r) => (
        <Menu
          placement="bottom-end"
          label={`${r.name} actions`}
          trigger={(t) => (
            <IconButton {...t} label={`Actions for ${r.name}`} size="sm">
              <MoreHorizontal size={14} />
            </IconButton>
          )}
        >
          <MenuItem icon={<Pencil size={13} />} onSelect={() => setRenaming(r)}>
            Rename
          </MenuItem>
          <MenuItem icon={<FolderGit2 size={13} />} onSelect={() => setRestricting(r)}>
            Repositories…
          </MenuItem>
          <MenuItem icon={r.status === 'disabled' ? <Power size={13} /> : <PowerOff size={13} />} onSelect={() => update.mutate({ id: r.id, disabled: r.status !== 'disabled' })}>
            {r.status === 'disabled' ? 'Enable' : 'Disable'}
          </MenuItem>
          <MenuSeparator />
          <MenuItem
            icon={<Trash2 size={13} />}
            tone="danger"
            onSelect={async () => {
              const ok = await confirm({
                title: `Remove ${r.name}?`,
                description: `Its credentials stop working${r.busy ? ` and its ${r.busy} running job(s) fail` : ''}.`,
                confirmLabel: 'Remove runner',
              })
              if (ok) remove.mutate(r.id)
            }}
          >
            Remove
          </MenuItem>
        </Menu>
      ),
    },
  ]

  return (
    <Container width="wide">
      <SubHeader
        title="Runners"
        as="h2"
        description="Machines that run CI jobs in Docker. Each pulls jobs from this server."
        actions={
          <Button variant="primary" icon={<Plus size={13} />} loading={create.isPending} onClick={() => create.mutate()}>
            Register runner
          </Button>
        }
      />
      {runners.data && (
        <div className="mb-5 grid grid-cols-2 gap-3 md:grid-cols-4">
          <StatCard label="Runners online" value={`${online} / ${list.length}`} icon={<Cpu size={15} />} tone={list.length && !online ? 'danger' : online ? 'success' : undefined} />
          <StatCard label="Job slots" value={slots} icon={<Layers size={15} />} hint="on online runners" />
          <StatCard label="Running jobs" value={runners.data.running_jobs} icon={<Play size={15} />} />
          <StatCard label="Queued jobs" value={runners.data.queued_jobs} icon={<Hourglass size={15} />} tone={runners.data.queued_jobs > 0 ? 'warning' : undefined} />
        </div>
      )}
      {err && <Alert className="mb-4">{errorMessage(err)}</Alert>}
      {runners.isError ? (
        <ErrorState error={runners.error} className="p-0" />
      ) : runners.data && list.length === 0 ? (
        <Card>
          <EmptyState
            icon={<Cpu size={20} />}
            title="No runners registered"
            action={
              <Button icon={<Plus size={13} />} loading={create.isPending} onClick={() => create.mutate()}>
                Register runner
              </Button>
            }
          >
            CI jobs wait in the queue until a runner picks them up. Install tgp-runner on a machine with Docker and register it with a one-time token.
          </EmptyState>
        </Card>
      ) : (
        <div className="overflow-hidden rounded-lg border border-border bg-surface-1 shadow-card">
          <DataTable
            aria-label="Runners"
            columns={columns}
            rows={runners.data ? list : undefined}
            loading={runners.isPending}
            rowKey={(r) => r.id}
            rowProps={() => ({ 'data-testid': 'runner-row' })}
            defaultSort={{ id: 'name', dir: 'asc' }}
          />
        </div>
      )}
      {token && (
        <Dialog open onClose={() => setToken(null)} title="Register a runner" width="max-w-xl" footer={<Button variant="primary" onClick={() => setToken(null)}>Done</Button>}>
          <p className="text-fg-muted">
            Run this on the runner machine (it needs Docker and git). The token works once and expires <Time iso={token.expires_at} />. It won't be shown again.
          </p>
          <Field label="Command">{() => <SecretValue value={token.command} label="Register command" />}</Field>
          <Field label="Token">{() => <SecretValue value={token.token} label="Registration token" />}</Field>
        </Dialog>
      )}
      {restricting && (
        <ReposDialog
          runner={restricting}
          onClose={() => setRestricting(null)}
          onSave={(repos) =>
            update.mutateAsync({ id: restricting.id, ...(repos === 'all' ? { all_repos: true } : { repos }) }).then(() => setRestricting(null))
          }
        />
      )}
      {renaming && <RenameDialog runner={renaming} onClose={() => setRenaming(null)} onSave={(name) => update.mutateAsync({ id: renaming.id, name }).then(() => setRenaming(null))} />}
    </Container>
  )
}

function RenameDialog({ runner, onClose, onSave }: { runner: Runner; onClose: () => void; onSave: (name: string) => Promise<unknown> }) {
  const [name, setName] = useState(runner.name)
  const [busy, setBusy] = useState(false)
  return (
    <Dialog
      open
      onClose={onClose}
      title={`Rename ${runner.name}`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            loading={busy}
            disabled={!name.trim() || name === runner.name}
            onClick={() => {
              setBusy(true)
              void onSave(name.trim()).finally(() => setBusy(false))
            }}
          >
            Rename
          </Button>
        </>
      }
    >
      <Field label="Name">{(id) => <Input id={id} value={name} onChange={(e) => setName(e.target.value)} autoFocus />}</Field>
    </Dialog>
  )
}

const hostRisk =
  'This runner runs host jobs (container: none) for every repository. A host job can read the runner’s token and use it to receive any job this runner may run, including other repositories’ secrets. Restrict it to repositories whose writers may see each other’s secrets.'

function RunnerRepos({ runner }: { runner: Runner }) {
  const access = runnerRepoAccess(runner)
  if (access.kind === 'none') {
    return (
      <Tooltip content="It was restricted to repositories that have since been deleted, so it runs no jobs.">
        <span tabIndex={0} className="inline-flex rounded-md focus-visible:outline-2 focus-visible:outline-accent">
          <Badge tone="warning">No repositories</Badge>
        </span>
      </Tooltip>
    )
  }
  if (access.kind === 'all') {
    return (
      <span className="flex items-center gap-1.5 text-sm text-fg-muted">
        All repositories
        {access.unrestrictedHost && (
          <Tooltip content={hostRisk}>
            <span tabIndex={0} className="inline-flex rounded-md text-warning focus-visible:outline-2 focus-visible:outline-accent" aria-label="Unrestricted host runner">
              <AlertTriangle size={13} aria-hidden />
            </span>
          </Tooltip>
        )}
      </span>
    )
  }
  return (
    <div className="flex max-w-64 flex-wrap gap-1 py-1">
      {access.repos.map((name) => (
        <Link key={name} to="/$repo" params={{ repo: name }} className="rounded-md hover:text-accent">
          <Badge>{name}</Badge>
        </Link>
      ))}
    </div>
  )
}

function ReposDialog({ runner, onClose, onSave }: { runner: Runner; onClose: () => void; onSave: (repos: string[] | 'all') => Promise<unknown> }) {
  const [all, setAll] = useState(runner.all_repos)
  const [repos, setRepos] = useState<string[]>(runner.repos)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const host = runner.host_mode === 'trusted' || runner.host_mode === 'all'
  return (
    <Dialog
      open
      onClose={onClose}
      title={`Repositories for ${runner.name}`}
      description="Which repositories’ jobs this runner may run. The server enforces it, whatever the runner reports; jobs it is running now keep running."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            loading={busy}
            disabled={!all && repos.length === 0}
            onClick={() => {
              setBusy(true)
              setError(null)
              void onSave(all ? 'all' : repos)
                .catch(setError)
                .finally(() => setBusy(false))
            }}
          >
            Save
          </Button>
        </>
      }
    >
      <Checkbox checked={all} onChange={setAll} label="All repositories" hint="Including repositories created later." />
      {!all && <RepoAccessPicker selected={repos} onChange={setRepos} />}
      {all && host && <Alert tone="warning">{hostRisk}</Alert>}
      {error != null && <Alert>{errorMessage(error)}</Alert>}
    </Dialog>
  )
}
