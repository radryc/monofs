<script setup lang="ts">
import { ref, computed } from 'vue'
import { useAppStore } from '../stores/app'
import PageHeader from '../components/PageHeader.vue'
import DataCard from '../components/DataCard.vue'
import type { IngestResponse } from '../types/api'

const store = useAppStore()

const ingestionType = ref('git')
const fileSourceMode = ref<'upload' | 'path'>('upload')
const source = ref('')
const selectedFiles = ref<File[]>([])
const selectedRoot = ref('')
const refBranch = ref('')
const sourceId = ref('')
const fetchType = ref('blob')
const loading = ref(false)
const lastResult = ref<IngestResponse | null>(null)

const isFile = computed(() => ingestionType.value === 'file')

const sourceLabel = computed(() => {
  if (!isFile.value) return 'Repository URL'
  return fileSourceMode.value === 'upload' ? 'Local repository folder' : 'Path on router host'
})

const sourcePlaceholder = computed(() => {
  if (!isFile.value) return 'https://github.com/user/repo.git'
  if (fileSourceMode.value === 'upload') return 'Choose a folder from this computer'
  return '/srv/repos/myrepo'
})

function onFolderChange(event: Event) {
  const input = event.target as HTMLInputElement
  const previousRoot = selectedRoot.value
  selectedFiles.value = Array.from(input.files ?? [])
  const first = selectedFiles.value[0] as (File & { webkitRelativePath?: string }) | undefined
  selectedRoot.value = first?.webkitRelativePath?.split('/')[0] ?? ''
  if (selectedRoot.value && (!sourceId.value.trim() || sourceId.value === previousRoot)) {
    sourceId.value = selectedRoot.value
  }
}

function isIgnoredUploadPath(relPath: string): boolean {
  return relPath.split('/').includes('.git')
}

async function submit() {
  if (isFile.value && fileSourceMode.value === 'upload') {
    if (selectedFiles.value.length === 0) {
      store.addToast('error', 'Choose a folder to upload')
      return
    }
  } else if (!source.value.trim()) {
    store.addToast('error', isFile.value ? 'A local path is required' : 'Source URL is required')
    return
  }

  loading.value = true
  lastResult.value = null
  try {
    let data: IngestResponse
    if (isFile.value && fileSourceMode.value === 'upload') {
      data = await uploadFolder()
    } else {
      data = await startIngest()
    }

    lastResult.value = data
    if (data.success) {
      store.addToast('success', `Ingestion started: ${data.display_path || source.value || selectedRoot.value}`)
      source.value = ''
      refBranch.value = ''
      sourceId.value = ''
      selectedFiles.value = []
      selectedRoot.value = ''
    } else {
      store.addToast('error', data.message || 'Ingestion failed')
    }
  } catch (e) {
    store.addToast('error', e instanceof Error ? e.message : 'Network error')
  } finally {
    loading.value = false
  }
}

async function startIngest(): Promise<IngestResponse> {
  const params = new URLSearchParams({
    source: source.value.trim(),
    ref: refBranch.value.trim(),
    source_id: sourceId.value.trim(),
    ingestion_type: ingestionType.value,
    fetch_type: fetchType.value,
    replicate_data: 'false',
  })
  const res = await fetch('/api/ingest', {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: params.toString(),
  })
  return await res.json()
}

async function uploadFolder(): Promise<IngestResponse> {
  const form = new FormData()
  const displayPath = sourceId.value.trim() || selectedRoot.value || 'upload'
  form.append('source_id', displayPath)
  if (refBranch.value.trim()) {
    form.append('ref', refBranch.value.trim())
  }

  let appended = 0
  for (const file of selectedFiles.value) {
    const relPath = file.webkitRelativePath || file.name
    if (isIgnoredUploadPath(relPath)) continue
    form.append('files', file, relPath)
    form.append('paths', relPath)
    appended++
  }
  if (appended === 0) {
    throw new Error('The selected folder contains no uploadable files')
  }

  const res = await fetch('/api/ingest/file', { method: 'POST', body: form })
  return await res.json()
}
</script>

<template>
  <div>
    <PageHeader title="Ingest" subtitle="Add a new source to the MonoFS cluster" />

    <div class="grid grid-cols-1 xl:grid-cols-2 gap-6">
      <!-- Ingest form -->
      <DataCard>
        <template #header>
          <h2 class="text-sm font-semibold text-slate-200">New Ingestion</h2>
        </template>
        <form @submit.prevent="submit" class="px-6 py-5 space-y-5">
          <!-- Source type -->
          <div>
            <label class="block text-sm font-semibold text-slate-200 mb-2">
              Source Type <span class="text-rose-400">*</span>
            </label>
            <select
              v-model="ingestionType"
              class="w-full bg-slate-800/60 border border-slate-700/40 rounded-lg px-4 py-2.5 text-sm text-slate-200 focus:outline-none focus:border-violet-500/60 focus:ring-1 focus:ring-violet-500/20"
            >
              <option value="git">Git Repository</option>
              <option value="file">Local Directory</option>
              <option value="s3" disabled>S3 Bucket (Coming Soon)</option>
            </select>
          </div>

          <!-- Local source mode -->
          <div v-if="isFile">
            <label class="block text-sm font-semibold text-slate-200 mb-2">Local Source</label>
            <div class="grid grid-cols-2 gap-2">
              <button
                type="button"
                @click="fileSourceMode = 'upload'"
                class="px-3 py-2 rounded-lg text-sm font-medium border transition-colors"
                :class="fileSourceMode === 'upload'
                  ? 'bg-violet-600/20 text-violet-200 border-violet-500/40'
                  : 'bg-slate-800/40 text-slate-400 border-slate-700/40 hover:text-slate-200'"
              >
                Upload from this computer
              </button>
              <button
                type="button"
                @click="fileSourceMode = 'path'"
                class="px-3 py-2 rounded-lg text-sm font-medium border transition-colors"
                :class="fileSourceMode === 'path'
                  ? 'bg-violet-600/20 text-violet-200 border-violet-500/40'
                  : 'bg-slate-800/40 text-slate-400 border-slate-700/40 hover:text-slate-200'"
              >
                Path on router host
              </button>
            </div>
          </div>

          <!-- Source input -->
          <div v-if="!isFile || fileSourceMode === 'path'">
            <label class="block text-sm font-semibold text-slate-200 mb-2">
              {{ sourceLabel }} <span class="text-rose-400">*</span>
            </label>
            <input
              v-model="source"
              type="text"
              :placeholder="sourcePlaceholder"
              required
              class="w-full bg-slate-800/60 border border-slate-700/40 rounded-lg px-4 py-2.5 text-sm text-slate-200 placeholder-slate-500 focus:outline-none focus:border-violet-500/60 focus:ring-1 focus:ring-violet-500/20"
            />
            <p v-if="!isFile" class="text-xs text-slate-500 mt-1">Supports GitHub, GitLab, Gitea, etc.</p>
            <p v-else class="text-xs text-slate-500 mt-1">
              Must be a directory readable by the MonoFS router process. Use folder upload when the router is remote.
            </p>
          </div>

          <!-- Folder upload -->
          <div v-else>
            <label class="block text-sm font-semibold text-slate-200 mb-2">
              {{ sourceLabel }} <span class="text-rose-400">*</span>
            </label>
            <input
              type="file"
              webkitdirectory
              directory
              multiple
              @change="onFolderChange"
              class="block w-full text-sm text-slate-300 file:mr-4 file:py-2 file:px-4 file:rounded-lg file:border-0 file:text-sm file:font-semibold file:bg-violet-600/20 file:text-violet-200 hover:file:bg-violet-600/30"
            />
            <p class="text-xs text-slate-500 mt-1">
              The folder's working tree is uploaded to the router. Git internals (`.git`) are skipped.
            </p>
            <p v-if="selectedRoot" class="text-xs text-violet-300 mt-1">
              Selected: {{ selectedRoot }} ({{ selectedFiles.length }} files)
            </p>
          </div>

          <!-- Branch -->
          <div v-if="!isFile">
            <label class="block text-sm font-medium text-slate-300 mb-2">Branch</label>
            <input
              v-model="refBranch"
              type="text"
              placeholder="main"
              class="w-full bg-slate-800/60 border border-slate-700/40 rounded-lg px-4 py-2.5 text-sm text-slate-200 placeholder-slate-500 focus:outline-none focus:border-violet-500/60 focus:ring-1 focus:ring-violet-500/20"
            />
            <p class="text-xs text-slate-500 mt-1">Optional, defaults to "main"</p>
          </div>

          <!-- Advanced -->
          <details class="border border-slate-700/40 rounded-xl overflow-hidden">
            <summary class="px-4 py-3 cursor-pointer text-sm font-medium text-slate-300 hover:text-slate-200 select-none">
              ⚙️ Advanced Options
            </summary>
            <div class="px-4 pb-4 pt-3 border-t border-slate-700/40 space-y-4">
              <div>
                <label class="block text-sm font-medium text-slate-300 mb-2">Source ID (optional)</label>
                <input
                  v-model="sourceId"
                  type="text"
                  placeholder="Auto-generated from source"
                  class="w-full bg-slate-800/60 border border-slate-700/40 rounded-lg px-4 py-2.5 text-sm text-slate-200 placeholder-slate-500 focus:outline-none focus:border-violet-500/60 focus:ring-1 focus:ring-violet-500/20"
                />
                <p class="text-xs text-slate-500 mt-1">Custom display path for this source</p>
              </div>
              <div v-if="!isFile">
                <label class="block text-sm font-medium text-slate-300 mb-2">Storage Backend</label>
                <select
                  v-model="fetchType"
                  class="w-full bg-slate-800/60 border border-slate-700/40 rounded-lg px-4 py-2.5 text-sm text-slate-200 focus:outline-none focus:border-violet-500/60 focus:ring-1 focus:ring-violet-500/20"
                >
                  <option value="git">Git (Lazy Fetch)</option>
                  <option value="blob">Blob (Packager Archive)</option>
                  <option value="s3" disabled>S3 Storage (Coming Soon)</option>
                  <option value="local" disabled>Local Cache (Coming Soon)</option>
                </select>
              </div>
            </div>
          </details>

          <button
            type="submit"
            :disabled="loading"
            class="w-full py-3 rounded-xl text-sm font-semibold transition-all"
            :class="loading
              ? 'bg-violet-600/30 text-violet-300/50 cursor-not-allowed'
              : 'bg-violet-600/20 text-violet-300 border border-violet-500/30 hover:bg-violet-600/30'"
          >
            <span v-if="loading" class="flex items-center justify-center gap-2">
              <svg class="animate-spin w-4 h-4" viewBox="0 0 24 24" fill="none">
                <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"/>
                <path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"/>
              </svg>
              Ingesting...
            </span>
            <span v-else>Ingest Source</span>
          </button>
        </form>
      </DataCard>

      <!-- Result / info -->
      <div class="space-y-4">
        <DataCard v-if="lastResult">
          <template #header>
            <h2 class="text-sm font-semibold text-slate-200">Result</h2>
          </template>
          <div class="px-6 py-5">
            <div :class="lastResult.success ? 'text-emerald-400' : 'text-rose-400'" class="text-sm font-medium mb-2">
              {{ lastResult.success ? '✓ Success' : '✗ Failed' }}
            </div>
            <p class="text-sm text-slate-300">{{ lastResult.message }}</p>
          </div>
        </DataCard>

        <DataCard>
          <template #header>
            <h2 class="text-sm font-semibold text-slate-200">About Ingestion</h2>
          </template>
          <div class="px-6 py-5 space-y-3 text-sm text-slate-400">
            <p><span class="text-slate-300 font-medium">Git (Lazy Fetch)</span> — Files are fetched on-demand from the remote Git repository.</p>
            <p><span class="text-slate-300 font-medium">Blob (Packager Archive)</span> — Repository is archived as a blob package and stored in the MetaStore. Recommended for most workloads.</p>
            <p><span class="text-slate-300 font-medium">Local Directory</span> — Upload a folder from this computer, or ingest a path that already exists on the router host. Local Git repositories keep their commit metadata when ingested by path.</p>
            <p class="text-xs text-slate-500">Ingestion runs asynchronously. Check the Repositories page to monitor progress.</p>
          </div>
        </DataCard>
      </div>
    </div>
  </div>
</template>
