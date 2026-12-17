<script setup lang="ts">
import { ref, computed } from 'vue'
import { useAppStore } from '../stores/app'
import { useAutoRefresh, formatBytes, formatNumber } from '../composables/useAutoRefresh'
import PageHeader from '../components/PageHeader.vue'
import DataCard from '../components/DataCard.vue'
import NodeBadge from '../components/NodeBadge.vue'
import ProgressBar from '../components/ProgressBar.vue'
import {
  ChartColumn,
  CircleCheck,
  Download,
  FileText,
  HardDrive,
  Monitor,
  Network,
  Package,
  RefreshCw,
  Router,
  Search,
  ShieldCheck,
  ScrollText,
  TriangleAlert,
  Zap,
} from 'lucide-vue-next'
import type {
  RoutersData,
  FetcherClusterStats,
  SearchStatsData,
  ListClientsResponse,
  RepositoriesData,
  WorkspaceSyncJob,
  WorkspaceSyncJobsResponse,
} from '../types/api'

const store = useAppStore()

const routers = ref<RoutersData | null>(null)
const fetcherStats = ref<FetcherClusterStats | null>(null)
const searchStats = ref<SearchStatsData | null>(null)
const clients = ref<ListClientsResponse | null>(null)
const recentRepos = ref<RepositoriesData | null>(null)
const workspaceSyncJobs = ref<WorkspaceSyncJobsResponse | null>(null)

// Deduplicate nodes across multiple routers by node.id
const dedupedNodes = computed(() => {
  const map = new Map<string, any>()
  for (const router of routers.value?.routers ?? []) {
    const rname = router.name || router.url || 'local'
    for (const node of router.status?.nodes ?? []) {
      const key = node.id || node.address
      if (!map.has(key)) {
        map.set(key, { ...node, _routers: [rname] })
      } else {
        const ex = map.get(key)!
        if (!ex._routers.includes(rname)) ex._routers.push(rname)
        // Prefer healthy node data
        if (node.healthy && !ex.healthy) {
          const savedRouters = ex._routers
          Object.assign(ex, node)
          ex._routers = savedRouters
        }
        // Take max file count
        if ((node.file_count || 0) > (ex.file_count || 0)) ex.file_count = node.file_count
        // Merge backing_up arrays
        if (node.backing_up?.length) {
          ex.backing_up = [...new Set([...(ex.backing_up || []), ...node.backing_up])]
        }
      }
    }
  }
  return Array.from(map.values())
})

const totalNodes = computed(() => dedupedNodes.value.length)
const healthyNodes = computed(() => dedupedNodes.value.filter((n) => n.healthy).length)
const totalFiles = computed(() => dedupedNodes.value.reduce((s: number, n: any) => s + (n.file_count || 0), 0))
const totalRepos = ref(0)

const primaryRouterStatus = computed(() => {
  const all = routers.value?.routers ?? []
  const local = all.find((entry) => entry.local && entry.status)
  return local?.status ?? all.find((entry) => entry.status)?.status ?? null
})

const statusMetrics = computed<Record<string, number>>(() => primaryRouterStatus.value?.metrics ?? {})

function diskFree(node: { disk_free?: number; disk_total?: number; disk_used?: number }) {
  if (typeof node.disk_free === 'number') return node.disk_free
  return Math.max((node.disk_total || 0) - (node.disk_used || 0), 0)
}

async function load() {
  const [routersRes, fetchersRes, searchRes, clientsRes, reposRes, workspaceSyncJobsRes] = await Promise.allSettled([
    fetch('/api/routers').then((r) => r.json()),
    fetch('/api/fetchers').then((r) => r.json()),
    fetch('/api/search/stats').then((r) => r.json()),
    fetch('/api/clients').then((r) => r.json()),
    fetch('/api/repositories').then((r) => r.json()),
    fetch('/api/workspace-sync/jobs').then((r) => r.json()),
  ])

  if (routersRes.status === 'fulfilled') {
    routers.value = routersRes.value as RoutersData
    const r = routersRes.value as RoutersData
    totalRepos.value = 0
    // Deduplicate repos by storage_id across all routers
    const seenRepos = new Set<string>()
    for (const router of r.routers ?? []) {
      for (const repo of router.repositories?.repositories ?? []) {
        seenRepos.add(repo.storage_id)
      }
      if (!store.version && router.status?.version?.version) store.setVersion(router.status.version.version)
    }
    totalRepos.value = seenRepos.size
  }

  if (fetchersRes.status === 'fulfilled') fetcherStats.value = fetchersRes.value
  if (searchRes.status === 'fulfilled') searchStats.value = searchRes.value
  if (clientsRes.status === 'fulfilled') clients.value = clientsRes.value
  if (reposRes.status === 'fulfilled') recentRepos.value = reposRes.value
  if (workspaceSyncJobsRes.status === 'fulfilled') workspaceSyncJobs.value = workspaceSyncJobsRes.value
}

const heroStats = computed(() => [
  {
    icon: CircleCheck,
    label: 'Healthy nodes',
    value: loading.value ? '…' : `${healthyNodes.value}/${totalNodes.value}`,
    sub: totalNodes.value > 0 ? 'MetaStore nodes reporting healthy' : 'Waiting for node telemetry',
  },
  {
    icon: FileText,
    label: 'Total files',
    value: formatNumber(totalFiles.value),
    sub: 'Across the deduplicated MetaStore fleet',
  },
  {
    icon: HardDrive,
    label: 'Cache hit rate',
    value: fetcherStats.value && (fetcherStats.value.total_bytes_fetched || 0) > 0
      ? `${((fetcherStats.value.aggregated_hit_rate || 0) * 100).toFixed(1)}%`
      : '-',
    sub: fetcherStats.value
      ? ((fetcherStats.value.total_bytes_fetched || 0) > 0
          ? `${formatNumber(fetcherStats.value.total_bytes_fetched || 0)} fetched`
          : 'No external fetches yet')
      : 'Fetcher telemetry unavailable',
  },
  {
    icon: Package,
    label: 'Repositories',
    value: loading.value ? '…' : formatNumber(totalRepos.value),
    sub: 'Ingested repositories in this deployment',
  },
])

const secondaryStats = computed(() => [
  { icon: Router, label: 'Routers', value: routers.value?.routers?.length ?? '-' },
  { icon: Network, label: 'MetaStore nodes', value: loading.value ? '…' : totalNodes.value },
  { icon: Monitor, label: 'Clients', value: clients.value?.clients?.filter(c => c.state === 1)?.length ?? '-' },
  { icon: RefreshCw, label: 'Fetchers', value: fetcherStats.value ? `${fetcherStats.value.healthy_fetchers}/${fetcherStats.value.total_fetchers}` : '-' },
  { icon: Search, label: 'Search indexes', value: searchStats.value ? (searchStats.value.total_indexes ?? 0) : '-' },
  { icon: ChartColumn, label: 'Total searches', value: searchStats.value ? formatNumber(searchStats.value.searches_total) : '-' },
  { icon: Zap, label: 'Avg search', value: searchStats.value ? `${searchStats.value.avg_search_duration_ms?.toFixed(0) ?? 0}ms` : '-' },
  { icon: Download, label: 'Fetched from origin', value: fetcherStats.value ? formatBytes(fetcherStats.value.total_bytes_fetched || 0) : '-' },
  { icon: ShieldCheck, label: 'Active failovers', value: statusMetrics.value.failovers_active ?? '-' },
  { icon: ScrollText, label: 'Workspace WAL', value: statusMetrics.value.workspace_wal_enabled === 1 ? 'On-disk' : 'In-memory' },
])

const attentionCount = computed(() => {
  const unhealthyNodes = totalNodes.value - healthyNodes.value
  const failedJobs = (workspaceSyncJobs.value?.jobs ?? []).filter((job) => job.state === 4).length
  return unhealthyNodes + failedJobs
})

const { loading } = useAutoRefresh(load, 15_000)

const recentWorkspaceSyncJobs = computed(() => (workspaceSyncJobs.value?.jobs ?? []).slice(0, 5))

function recentActivity() {
  const repos = (recentRepos.value?.repositories ?? [])
    .filter(r => !r.in_progress)
  // Sort by ingested_at descending, take last 5
  return [...repos]
    .sort((a, b) => (b.ingested_at || 0) - (a.ingested_at || 0))
    .slice(0, 5)
}

function timeAgoUnix(ts: number): string {
  if (!ts) return '-'
  const diff = Math.floor(Date.now() / 1000) - ts
  if (diff < 60) return 'just now'
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`
  if (diff < 604800) return `${Math.floor(diff / 86400)}d ago`
  return new Date(ts * 1000).toLocaleDateString()
}

function workspaceSyncTimestamp(job: WorkspaceSyncJob): number {
  return job.finished_at_unix || job.started_at_unix || job.created_at_unix || 0
}

function workspaceSyncActionLabel(action: number): string {
  switch (action) {
    case 1:
      return 'Refresh'
    case 2:
      return 'Publish'
    default:
      return 'Sync'
  }
}

function workspaceSyncStateBadge(state: number): { label: string; class: string } {
  switch (state) {
    case 1:
      return {
        label: 'Queued',
        class: 'bg-slate-700/50 text-slate-200 border border-slate-600/40',
      }
    case 2:
      return {
        label: 'Running',
        class: 'bg-sky-500/10 text-sky-300 border border-sky-500/20',
      }
    case 3:
      return {
        label: 'Succeeded',
        class: 'bg-emerald-500/10 text-emerald-300 border border-emerald-500/20',
      }
    case 4:
      return {
        label: 'Failed',
        class: 'bg-rose-500/10 text-rose-300 border border-rose-500/20',
      }
    case 5:
      return {
        label: 'Cancelled',
        class: 'bg-amber-500/10 text-amber-300 border border-amber-500/20',
      }
    default:
      return {
        label: 'Unknown',
        class: 'bg-slate-700/50 text-slate-300 border border-slate-600/40',
      }
  }
}

function workspaceSyncSummary(job: WorkspaceSyncJob): string {
  const summary = job.summary
  const total = summary?.repositories_total ?? job.repositories?.length ?? 0
  const refreshed = summary?.repositories_refreshed ?? 0
  const published = summary?.repositories_published ?? 0
  const conflicted = summary?.repositories_conflicted ?? 0
  const failed = summary?.repositories_failed ?? 0
  const succeeded = summary?.repositories_succeeded ?? 0

  const parts = [`${formatNumber(total)} repo${total === 1 ? '' : 's'}`]
  if (published > 0) parts.push(`${published} published`)
  if (refreshed > 0) parts.push(`${refreshed} refreshed`)
  if (conflicted > 0) parts.push(`${conflicted} conflicted`)
  if (failed > 0) parts.push(`${failed} failed`)
  if (published === 0 && refreshed === 0 && conflicted === 0 && failed === 0 && succeeded > 0) {
    parts.push(`${succeeded} clean`)
  }
  return parts.join(' · ')
}

function workspaceSyncRepoStatus(status: number): { label: string; class: string } {
  switch (status) {
    case 1:
      return { label: 'Unchanged', class: 'bg-slate-700/50 text-slate-200 border border-slate-600/40' }
    case 2:
      return { label: 'Refresh Needed', class: 'bg-amber-500/10 text-amber-300 border border-amber-500/20' }
    case 3:
      return { label: 'Refreshed', class: 'bg-emerald-500/10 text-emerald-300 border border-emerald-500/20' }
    case 4:
      return { label: 'Conflict', class: 'bg-rose-500/10 text-rose-300 border border-rose-500/20' }
    case 5:
      return { label: 'Failed', class: 'bg-rose-500/10 text-rose-300 border border-rose-500/20' }
    case 6:
      return { label: 'Cancelled', class: 'bg-amber-500/10 text-amber-300 border border-amber-500/20' }
    case 7:
      return { label: 'Published', class: 'bg-sky-500/10 text-sky-300 border border-sky-500/20' }
    default:
      return { label: 'Unknown', class: 'bg-slate-700/50 text-slate-300 border border-slate-600/40' }
  }
}

function shortHash(value: string | undefined): string {
  if (!value) return '-'
  return value.length > 10 ? value.slice(0, 10) : value
}
</script>

<template>
  <div>
    <PageHeader title="Dashboard" subtitle="Overview across all routers in your MonoFS deployment" />

    <!-- Hero health signals -->
    <div class="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-4 mb-4">
      <article v-for="stat in heroStats" :key="stat.label" class="s-card p-5">
        <div class="flex items-center gap-2 text-[12px] font-bold uppercase tracking-[0.12em] text-slate-400">
          <component :is="stat.icon" class="w-4 h-4 text-accent-blue" aria-hidden="true" />
          {{ stat.label }}
        </div>
        <div class="mt-3 font-display text-2xl font-bold text-slate-100">{{ stat.value }}</div>
        <p class="mt-1 text-xs text-slate-400">{{ stat.sub }}</p>
      </article>
    </div>

    <div v-if="attentionCount > 0" class="mb-4 flex items-center gap-3 rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-200">
      <TriangleAlert class="w-4 h-4 shrink-0" />
      <span>{{ attentionCount }} item{{ attentionCount === 1 ? '' : 's' }} need attention — review unhealthy nodes and failed sync jobs below.</span>
    </div>

    <!-- Secondary metrics -->
    <div class="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-4 mb-6">
      <article
        v-for="(stat, idx) in secondaryStats"
        :key="stat.label"
        class="s-card p-5 min-h-[124px]"
        :class="idx === secondaryStats.length - 2 && secondaryStats.length % 4 === 2 ? 'xl:col-span-2' : idx === secondaryStats.length - 1 && secondaryStats.length % 4 === 2 ? 'xl:col-span-2' : ''"
      >
        <div class="flex items-center gap-2 text-[12px] font-bold uppercase tracking-[0.12em] text-slate-400">
          <component :is="stat.icon" class="w-4 h-4 text-accent-blue" aria-hidden="true" />
          {{ stat.label }}
        </div>
        <div class="mt-3 font-display text-2xl font-bold text-slate-100">{{ stat.value }}</div>
      </article>
    </div>

    <!-- Routers overview -->
    <DataCard :loading="loading" class="mb-6">
      <template #header>
        <div class="flex items-center justify-between">
          <div>
            <h2 class="text-base font-semibold text-slate-200">Routers Overview</h2>
            <p class="text-xs text-slate-400 mt-0.5">Status and health by router — refreshes every 15s</p>
          </div>
        </div>
      </template>

      <div v-if="routers && routers.routers?.length" class="divide-y divide-slate-700/30">
        <div v-for="r in routers.routers" :key="r.url || r.name"
          class="px-6 py-4 flex items-center justify-between gap-4 flex-wrap">
          <div class="flex items-center gap-3">
            <NodeBadge :healthy="(r.status?.nodes?.filter(n => n.healthy).length ?? 0) === (r.status?.nodes?.length ?? 0) && !r.error" />
            <div>
              <div class="text-sm font-semibold text-slate-200">{{ r.name || r.url || 'local' }}</div>
              <div class="text-xs text-slate-500">v{{ r.status?.version?.version || '?' }}</div>
            </div>
            <span v-if="r.status?.drain_mode?.active"
              class="inline-flex items-center gap-1 text-xs px-2 py-0.5 rounded-full bg-amber-500/15 text-amber-300 border border-amber-500/20"><TriangleAlert class="w-3.5 h-3.5" /> Drain</span>
            <span v-if="r.error"
              class="text-xs px-2 py-0.5 rounded-full bg-rose-500/15 text-rose-300 border border-rose-500/20">{{ r.error }}</span>
          </div>
          <div class="flex items-center gap-4 text-xs text-slate-400">
            <span>{{ r.status?.nodes?.length ?? 0 }} nodes</span>
            <span>{{ r.repositories?.repositories?.length ?? 0 }} repos</span>
            <span v-if="r.repositories?.repositories?.filter(rp => rp.in_progress)?.length">
              {{ r.repositories.repositories.filter(rp => rp.in_progress).length }} ingesting
            </span>
          </div>
        </div>
      </div>
      <div v-else-if="routers" class="px-6 py-6 text-sm text-slate-400">No routers are reporting yet. Check router connectivity and refresh.</div>
    </DataCard>

    <!-- MetaStore Nodes — deduplicated across all routers -->
    <DataCard :loading="loading" class="mb-6">
      <template #header>
        <div class="flex items-center justify-between">
          <div>
            <h2 class="text-base font-semibold text-slate-200">MetaStore Nodes</h2>
            <p class="text-xs text-slate-400 mt-0.5">Deduplicated — {{ dedupedNodes.length }} unique node{{ dedupedNodes.length !== 1 ? 's' : '' }} ({{ healthyNodes }} healthy)</p>
          </div>
        </div>
      </template>
      <div v-if="dedupedNodes.length" class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4 2xl:grid-cols-5 gap-2 p-3">
        <div v-for="node in dedupedNodes" :key="node.id"
          class="rounded-lg border px-3 py-2.5 flex flex-col gap-1.5 transition-colors text-xs"
          :class="node.healthy ? 'bg-slate-800/40 border-slate-700/40' : 'bg-rose-950/20 border-rose-700/30'">

          <!-- Top: status + node name -->
          <div class="flex items-center gap-1.5">
            <NodeBadge :healthy="node.healthy" />
            <span class="font-semibold text-slate-200 truncate leading-tight">{{ node.id }}</span>
          </div>

          <!-- Metrics: single row per field -->
          <div class="flex items-center justify-between gap-1">
            <span class="text-slate-500">Files</span>
            <span class="text-slate-300 font-medium">{{ formatNumber(node.file_count) }}</span>
          </div>

          <div>
            <div class="flex items-center justify-between gap-1 mb-0.5">
              <span class="text-slate-500">Disk</span>
              <span v-if="node.disk_total" class="text-slate-300 whitespace-nowrap tabular-nums">
                {{ formatBytes(node.disk_used) }} / {{ formatBytes(diskFree(node)) }}
                <span class="text-slate-500">({{ Math.round((node.disk_used / node.disk_total) * 100) }}%)</span>
              </span>
              <span v-else class="text-slate-500">-</span>
            </div>
            <ProgressBar v-if="node.disk_total" :value="Math.round((node.disk_used / node.disk_total) * 100)" />
          </div>

          <div class="flex items-center justify-between gap-1">
            <span class="text-slate-500">KVS</span>
            <span v-if="node.kvs?.healthy" class="inline-flex items-center gap-1 text-emerald-400"><CircleCheck class="w-3.5 h-3.5" /> {{ node.kvs?.mode || 'OK' }}</span>
            <span v-else-if="node.kvs?.enabled === false" class="text-slate-500">disabled</span>
            <span v-else-if="node.kvs" class="inline-flex items-center gap-1 text-rose-400"><TriangleAlert class="w-3.5 h-3.5" /> err</span>
            <span v-else class="text-slate-500">-</span>
          </div>

          <div v-if="node._routers?.length > 1" class="flex items-center justify-between gap-1">
            <span class="text-slate-500">Via</span>
            <span class="text-slate-400 truncate">{{ node._routers.join(', ') }}</span>
          </div>

          <!-- State badges -->
          <div v-if="node.backing_up?.length || node.sync_progress > 0 || node.covered_by" class="flex flex-wrap gap-1 pt-0.5">
            <span v-if="node.backing_up?.length" class="px-1 py-0.5 rounded bg-amber-500/10 text-amber-400 border border-amber-500/20">⟳ backup</span>
            <span v-if="node.sync_progress > 0" class="px-1 py-0.5 rounded bg-sky-500/10 text-sky-400 border border-sky-500/20">⟳ {{ (node.sync_progress * 100).toFixed(0) }}%</span>
            <span v-if="node.covered_by" class="px-1 py-0.5 rounded bg-slate-700/40 text-slate-400 border border-slate-600/30">covered</span>
          </div>
        </div>
      </div>
      <div v-else class="py-8 text-center text-slate-400 text-sm">No nodes found</div>
    </DataCard>

    <DataCard :loading="loading" class="mb-6">
      <template #header>
        <div class="flex items-center justify-between gap-4 flex-wrap">
          <div>
            <h2 class="text-base font-semibold text-slate-200">Workspace Sync Jobs</h2>
            <p class="text-xs text-slate-400 mt-0.5">Latest refresh and publish jobs from the router control plane</p>
          </div>
          <div class="text-xs text-slate-500">
            {{ recentWorkspaceSyncJobs.length }} recent job{{ recentWorkspaceSyncJobs.length === 1 ? '' : 's' }}
          </div>
        </div>
      </template>

      <div v-if="recentWorkspaceSyncJobs.length" class="divide-y divide-slate-700/30">
        <div
          v-for="job in recentWorkspaceSyncJobs"
          :key="job.job_id"
          class="px-6 py-4 flex items-start justify-between gap-4 flex-wrap"
        >
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <span class="text-xs px-2 py-0.5 rounded-full font-medium" :class="workspaceSyncStateBadge(job.state).class">
                {{ workspaceSyncStateBadge(job.state).label }}
              </span>
              <span class="text-sm font-semibold text-slate-200">
                {{ workspaceSyncActionLabel(job.action) }}
              </span>
              <span class="text-xs text-slate-500 truncate">
                {{ job.workspace_id || 'workspace' }}
              </span>
            </div>
            <div class="mt-1 text-xs text-slate-400 truncate">
              {{ workspaceSyncSummary(job) }}
            </div>
            <div v-if="job.error_message" class="mt-1 text-xs text-rose-300 truncate">
              {{ job.error_message }}
            </div>
            <div v-if="job.repositories?.length" class="mt-3 space-y-2 max-w-3xl">
              <div
                v-for="repo in job.repositories.slice(0, 4)"
                :key="`${job.job_id}-${repo.storage_id || repo.display_path}`"
                class="rounded-xl border border-slate-700/30 bg-slate-900/30 px-3 py-2"
              >
                <div class="flex items-center justify-between gap-3 flex-wrap">
                  <div class="text-xs font-medium text-slate-200 truncate">
                    {{ repo.display_path || repo.storage_id || 'repository' }}
                  </div>
                  <span class="text-[12px] px-2 py-0.5 rounded-full font-medium" :class="workspaceSyncRepoStatus(repo.status).class">
                    {{ workspaceSyncRepoStatus(repo.status).label }}
                  </span>
                </div>
                <div class="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-[12px] text-slate-400">
                  <span v-if="repo.target_branch">branch {{ repo.target_branch }}</span>
                  <span v-if="repo.pushed_commit">pushed {{ shortHash(repo.pushed_commit) }}</span>
                  <span v-else-if="repo.remote_commit">remote {{ shortHash(repo.remote_commit) }}</span>
                  <span v-if="repo.conflict_reason" class="text-rose-300">{{ repo.conflict_reason }}</span>
                </div>
                <div v-if="repo.message" class="mt-1 text-[12px] text-slate-500 break-words">
                  {{ repo.message }}
                </div>
              </div>
              <div v-if="job.repositories.length > 4" class="text-[12px] text-slate-500">
                {{ job.repositories.length - 4 }} more repos in this job
              </div>
            </div>
          </div>
          <div class="shrink-0 text-right text-xs text-slate-500">
            <div>{{ timeAgoUnix(workspaceSyncTimestamp(job)) }}</div>
            <div v-if="job.requested_by_client_id" class="mt-1 truncate max-w-48">
              {{ job.requested_by_client_id }}
            </div>
          </div>
        </div>
      </div>
      <div v-else class="px-6 py-8 text-center text-sm text-slate-500">
        No workspace sync jobs yet
      </div>
    </DataCard>

    <!-- Bottom row: Cluster health + Fetcher cluster + Search + Recent Activity -->
    <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-6">
      <!-- Cluster Health -->
      <DataCard :loading="loading" class="min-w-0">
        <template #header>
          <h2 class="text-sm font-semibold text-slate-200">Cluster Health</h2>
        </template>
        <div class="px-6 py-5 text-center">
          <div class="text-5xl font-bold mb-1"
            :class="totalNodes > 0 && healthyNodes === totalNodes ? 'text-emerald-400' : 'text-amber-400'">
            {{ totalNodes > 0 ? Math.round((healthyNodes / totalNodes) * 100) : 0 }}%
          </div>
          <div class="text-xs text-slate-400">{{ healthyNodes }}/{{ totalNodes }} nodes healthy</div>
        </div>
      </DataCard>

      <!-- Fetcher Cluster -->
      <DataCard :loading="loading" class="min-w-0">
        <template #header>
          <h2 class="text-sm font-semibold text-slate-200">Fetcher Cluster</h2>
        </template>
        <div class="px-6 py-5 space-y-2.5 text-xs">
          <div class="flex justify-between">
            <span class="text-slate-500">Healthy</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ fetcherStats?.healthy_fetchers ?? '-' }}/{{ fetcherStats?.total_fetchers ?? '-' }}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-slate-500">Cache Hit</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ fetcherStats && (fetcherStats.total_bytes_fetched || 0) > 0 ? `${((fetcherStats.aggregated_hit_rate || 0) * 100).toFixed(1)}%` : '-' }}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-slate-500">Data Served</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ fetcherStats ? formatBytes(fetcherStats.total_bytes_served) : '-' }}</span>
          </div>
        </div>
      </DataCard>

      <!-- Search Engine -->
      <DataCard :loading="loading" class="min-w-0">
        <template #header>
          <h2 class="text-sm font-semibold text-slate-200">Search Engine</h2>
        </template>
        <div class="px-6 py-5 space-y-2.5 text-xs">
          <div class="flex justify-between">
            <span class="text-slate-500">Indexes</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ searchStats ? (searchStats.total_indexes ?? 0) : '-' }}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-slate-500">Searches</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ searchStats ? formatNumber(searchStats.searches_total) : '-' }}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-slate-500">Avg Time</span>
            <span class="text-slate-300 font-medium tabular-nums">{{ searchStats ? `${searchStats.avg_search_duration_ms?.toFixed(0) ?? 0}ms` : '-' }}</span>
          </div>
        </div>
      </DataCard>

      <!-- Recent Activity -->
      <DataCard :loading="loading" class="min-w-0">
        <template #header>
          <h2 class="text-sm font-semibold text-slate-200">Recent Activity</h2>
        </template>
        <div class="divide-y divide-slate-700/20">
          <div v-if="recentActivity().length" v-for="repo in recentActivity()" :key="repo.storage_id"
            class="px-4 py-3 text-xs">
            <div class="text-slate-300 truncate">{{ repo.repo_url || repo.repo_id }}</div>
            <div class="flex justify-between mt-1">
              <span class="text-slate-500">{{ formatNumber(repo.files_count) }} {{ repo.files_count === 1 ? 'file' : 'files' }}</span>
              <span class="text-slate-500">{{ timeAgoUnix(repo.ingested_at) }}</span>
            </div>
          </div>
          <div v-else class="px-4 py-6 text-center text-xs text-slate-500">No recent activity</div>
        </div>
      </DataCard>
    </div>
  </div>
</template>
