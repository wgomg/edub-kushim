<script>
	import { onMount } from 'svelte';
	import { api } from '#lib/api.js';
	import { toastStore } from '#lib/stores/toastStore.svelte.js';
	import AttentionPanel from '#lib/components/AttentionPanel.svelte';
	import ActiveTasksStrip from '#lib/components/ActiveTasksStrip.svelte';
	import TaskStatusPanel from '#lib/components/TaskStatusPanel.svelte';
	import BatchOverviewPanel from '#lib/components/BatchOverviewPanel.svelte';
	import LibraryStatsPanel from '#lib/components/LibraryStatsPanel.svelte';
	import RecentDocumentsPanel from '#lib/components/RecentDocumentsPanel.svelte';
	import ServicesPanel from '#lib/components/ServicesPanel.svelte';
	import StoragePanel from '#lib/components/StoragePanel.svelte';
	import DocumentAnalyticsPanel from '#lib/components/DocumentAnalyticsPanel.svelte';

	const COLLAPSED_KEY = 'edub:dashboard:collapsed';
	const REFRESH_MS = 10000;

	let status = $state('loading');
	let dashboard = $state(null);
	let recentDocs = $state([]);
	let lastUpdated = $state(null);
	let fetching = $state(false);
	let autoRefresh = $state(false);
	let nextRefreshAt = $state(0);
	let now = $state(Date.now());
	let pageHidden = $state(false);
	let collapsed = $state({ storage: false, insights: false });
	let fetchingGuard = false;

	const timeFormatter = new Intl.DateTimeFormat(undefined, {
		hour: '2-digit',
		minute: '2-digit',
		second: '2-digit'
	});

	let metaText = $derived.by(() => {
		if (status === 'loading') return 'Loading…';
		if (status === 'error') return 'Not updated';
		if (fetching) return 'Updating…';
		let text = lastUpdated ? `Updated ${timeFormatter.format(lastUpdated)}` : '';
		if (autoRefresh) {
			if (pageHidden) {
				text += ' · paused (tab hidden)';
			} else if (nextRefreshAt) {
				const secs = Math.max(0, Math.ceil((nextRefreshAt - now) / 1000));
				text += ` · next in ${secs}s`;
			}
		}
		return text;
	});

	let refreshLabel = $derived(status === 'error' ? 'Retry' : fetching ? 'Refreshing…' : 'Refresh');

	async function loadDashboard({ initial = false, manual = false } = {}) {
		if (fetchingGuard) return;
		fetchingGuard = true;
		fetching = true;
		try {
			const [docs, data] = await Promise.all([api.documents.list(15, 0), api.dashboard()]);
			if (!data) {
				if (initial || !dashboard) {
					status = 'error';
					dashboard = null;
				} else {
					toastStore.error('Refresh failed — showing the last loaded data');
				}
			} else {
				dashboard = data;
				if (Array.isArray(docs)) recentDocs = docs;
				status = 'ready';
				lastUpdated = new Date();
			}
		} catch {
			if (initial || !dashboard) {
				status = 'error';
				dashboard = null;
			} else {
				toastStore.error('Refresh failed — showing the last loaded data');
			}
		} finally {
			fetchingGuard = false;
			fetching = false;
		}
		if (manual && status === 'ready') toastStore.success('Dashboard refreshed');
	}

	async function retry() {
		status = 'loading';
		await loadDashboard({ initial: true });
	}

	function handleRefresh() {
		if (status === 'error') {
			retry();
			return;
		}
		loadDashboard({ manual: true });
	}

	function toggleAuto() {
		if (status !== 'ready') return;
		autoRefresh = !autoRefresh;
		if (autoRefresh) {
			nextRefreshAt = Date.now() + REFRESH_MS;
			loadDashboard();
			toastStore.info('Auto-refresh enabled — every 10 seconds');
		} else {
			nextRefreshAt = 0;
			toastStore.info('Auto-refresh disabled');
		}
	}

	function toggleCollapse(key) {
		collapsed = { ...collapsed, [key]: !collapsed[key] };
		try {
			localStorage.setItem(COLLAPSED_KEY, JSON.stringify(collapsed));
		} catch {
			// storage unavailable; collapse state stays in memory only
		}
	}

	onMount(() => {
		try {
			const raw = localStorage.getItem(COLLAPSED_KEY);
			if (raw) {
				const parsed = JSON.parse(raw);
				collapsed = {
					storage: !!parsed.storage,
					insights: !!parsed.insights
				};
			}
		} catch {
			// ignore malformed stored state
		}

		const onVisibility = () => {
			pageHidden = document.hidden;
		};
		pageHidden = document.hidden;
		document.addEventListener('visibilitychange', onVisibility);

		loadDashboard({ initial: true });

		const tickTimer = setInterval(() => {
			now = Date.now();
			if (
				autoRefresh &&
				!pageHidden &&
				status === 'ready' &&
				nextRefreshAt &&
				Date.now() >= nextRefreshAt
			) {
				nextRefreshAt = Date.now() + REFRESH_MS;
				loadDashboard();
			}
		}, 1000);

		return () => {
			clearInterval(tickTimer);
			document.removeEventListener('visibilitychange', onVisibility);
		};
	});
</script>

<div class="mx-auto max-w-[86rem] space-y-4">
	<header class="flex flex-wrap items-start justify-between gap-3">
		<div>
			<h1 class="text-2xl font-semibold text-parchment-200">Dashboard</h1>
			<p class="mt-1 text-[0.8125rem] text-parchment-500">Operations and library at a glance</p>
		</div>
		<div class="flex flex-wrap items-center gap-2">
			<span class="text-xs text-parchment-500 tabular-nums">{metaText}</span>
			<button
				type="button"
				disabled={fetching || status === 'loading'}
				onclick={handleRefresh}
				class="inline-flex items-center gap-1.5 rounded-md border border-clay-700 px-2.5 py-1.5 text-xs font-medium text-parchment-300 transition-colors hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:cursor-default disabled:opacity-50"
			>
				<svg
					class="size-3.5 {fetching ? 'animate-spin motion-reduce:animate-none' : ''}"
					viewBox="0 0 16 16"
					fill="none"
					stroke="currentColor"
					stroke-width="1.4"
					stroke-linecap="round"
					stroke-linejoin="round"
					aria-hidden="true"
				>
					<path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9" />
					<path d="M13.5 2.5v3.2h-3.2" />
				</svg>
				<span>{refreshLabel}</span>
			</button>
			<button
				type="button"
				aria-pressed={autoRefresh}
				disabled={status !== 'ready'}
				onclick={toggleAuto}
				title="Refreshes every 10 seconds; pauses while this tab is hidden."
				class="inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1.5 text-xs font-medium transition-colors focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:cursor-default disabled:opacity-50 {autoRefresh
					? 'border-gold-500 bg-gold-500/15 text-gold-300'
					: 'border-clay-700 text-parchment-300 hover:border-gold-500 hover:text-gold-400'}"
			>
				<span
					class="size-1.5 rounded-full {autoRefresh
						? 'animate-pulse bg-gold-400 motion-reduce:animate-none'
						: 'bg-parchment-600'}"
					aria-hidden="true"
				></span>
				Auto-refresh · 10s
			</button>
		</div>
	</header>

	{#if status === 'loading'}
		<div class="space-y-4" aria-busy="true">
			<p class="sr-only" role="status">Loading dashboard…</p>
			<div class="rounded-lg border border-clay-800 bg-clay-900 p-4">
				<div class="h-3 w-40 animate-pulse rounded bg-clay-800"></div>
				<div class="mt-3 h-3 w-full animate-pulse rounded bg-clay-800"></div>
			</div>
			<div class="grid grid-cols-1 gap-4 xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
				<div class="flex flex-col gap-4">
					{#each [1, 2, 3] as panel (panel)}
						<div class="rounded-lg border border-clay-800 bg-clay-900 p-4">
							<div class="h-3 w-32 animate-pulse rounded bg-clay-800"></div>
							<div class="mt-3 h-16 w-full animate-pulse rounded bg-clay-800"></div>
						</div>
					{/each}
				</div>
				<div class="flex flex-col gap-4">
					{#each [1, 2] as panel (panel)}
						<div class="rounded-lg border border-clay-800 bg-clay-900 p-4">
							<div class="h-3 w-32 animate-pulse rounded bg-clay-800"></div>
							<div class="mt-3 h-16 w-full animate-pulse rounded bg-clay-800"></div>
						</div>
					{/each}
				</div>
			</div>
			<div class="rounded-lg border border-clay-800 bg-clay-900 p-4">
				<div class="h-3 w-32 animate-pulse rounded bg-clay-800"></div>
				<div class="mt-3 h-16 w-full animate-pulse rounded bg-clay-800"></div>
			</div>
		</div>
	{:else if status === 'error'}
		<section
			class="flex items-start gap-3.5 rounded-lg border border-terracotta-500/40 bg-terracotta-500/5 p-5"
			role="alert"
		>
			<span
				class="inline-flex size-8 shrink-0 items-center justify-center rounded-full bg-terracotta-500/20 text-terracotta-300"
			>
				<svg
					class="size-4.5"
					viewBox="0 0 16 16"
					fill="none"
					stroke="currentColor"
					stroke-width="1.4"
					stroke-linecap="round"
					stroke-linejoin="round"
					aria-hidden="true"
				>
					<path d="M8 2.5 14 13H2L8 2.5Z" />
					<path d="M8 6.5v3.2" />
					<circle cx="8" cy="11.3" r="0.4" fill="currentColor" />
				</svg>
			</span>
			<div>
				<h2 class="text-base font-semibold text-parchment-100">Couldn't load the dashboard</h2>
				<p class="mt-1.5 text-[0.8125rem] text-parchment-400">
					The server didn't respond while loading the dashboard. Nothing was changed — try again to
					reload all panels.
				</p>
				<button
					type="button"
					onclick={retry}
					class="mt-3 inline-flex items-center gap-1.5 rounded-md border border-gold-500 bg-gold-500 px-3 py-1.5 text-xs font-medium text-clay-950 transition-colors hover:border-gold-600 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
				>
					<svg
						class="size-3.5"
						viewBox="0 0 16 16"
						fill="none"
						stroke="currentColor"
						stroke-width="1.4"
						stroke-linecap="round"
						stroke-linejoin="round"
						aria-hidden="true"
					>
						<path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9" />
						<path d="M13.5 2.5v3.2h-3.2" />
					</svg>
					Try again
				</button>
				<p class="mt-2 font-mono text-[0.6875rem] text-parchment-500">
					GET /api/v1/dashboard · network error · no cached data
				</p>
			</div>
		</section>
	{:else if dashboard}
		<AttentionPanel
			analytics={dashboard.analytics}
			processingHealth={dashboard.processing_health}
			reviewQueues={dashboard.review_queues}
			matcherOnline={dashboard.matcher_online ?? null}
		/>

		<div class="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
			<div class="flex min-w-0 flex-col gap-4">
				<ActiveTasksStrip
					tasks={dashboard.running_tasks?.tasks ?? []}
					count={dashboard.running_tasks?.count ?? 0}
					{now}
				/>
				<TaskStatusPanel
					waiting={dashboard.waiting ?? 0}
					pending={dashboard.pending ?? 0}
					processing={dashboard.processing ?? 0}
					health={dashboard.processing_health}
					completed={dashboard.completed ?? 0}
					failed={dashboard.failed ?? 0}
					cancelled={dashboard.cancelled ?? 0}
					discarded={dashboard.discarded ?? 0}
				/>
				<BatchOverviewPanel recentBatches={dashboard.recent_batches ?? []} {now} />
			</div>

			<div class="flex min-w-0 flex-col gap-4">
				<LibraryStatsPanel
					totalFiles={dashboard.total_files ?? 0}
					inboxFiles={dashboard.inbox_files ?? 0}
					originalsBytes={dashboard.originals_size_bytes ?? 0}
					processedBytes={dashboard.processed_size_bytes ?? 0}
					avgFileSizeBytes={dashboard.avg_file_size_bytes ?? 0}
					totalPages={dashboard.total_pages ?? 0}
					totalWords={dashboard.total_words ?? 0}
				/>
				<RecentDocumentsPanel docs={recentDocs.slice(0, 8)} {now} />
				<ServicesPanel
					matcherOnline={dashboard.matcher_online ?? null}
					missingTools={dashboard.processing_health?.missing_tools ?? 0}
				/>
			</div>
		</div>

		<StoragePanel
			originalTypeBreakdown={dashboard.original_type_breakdown ?? []}
			storageTrend={dashboard.storage_trend ?? []}
			collapsed={collapsed.storage}
			onToggleCollapse={() => toggleCollapse('storage')}
		/>

		<DocumentAnalyticsPanel
			analytics={dashboard.analytics}
			collapsed={collapsed.insights}
			onToggleCollapse={() => toggleCollapse('insights')}
		/>
	{/if}
</div>
