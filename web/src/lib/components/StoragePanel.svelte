<script>
	import CollapseToggle from '#lib/components/CollapseToggle.svelte';
	import StorageTrendChart from '#lib/components/StorageTrendChart.svelte';
	import { formatNumber, formatSize } from '#lib/utils/html.js';

	let {
		originalTypeBreakdown = [],
		storageTrend = [],
		collapsed = false,
		onToggleCollapse = () => {}
	} = $props();

	const DAY_MS = 86400000;
	const TYPE_COLORS = [
		'var(--color-gold-500)',
		'var(--color-lapis-400)',
		'var(--color-terracotta-400)',
		'var(--color-parchment-500)',
		'var(--color-gold-600)',
		'var(--color-lapis-600)',
		'var(--color-terracotta-700)',
		'var(--color-parchment-300)',
		'var(--color-terracotta-300)',
		'var(--color-gold-300)'
	];
	const TYPE_LABELS = {
		'application/pdf': 'PDF',
		'image/jpeg': 'JPEG',
		'image/png': 'PNG',
		'image/tiff': 'TIFF',
		'application/vnd.openxmlformats-officedocument.wordprocessingml.document': 'DOCX',
		'application/vnd.oasis.opendocument.text': 'ODT',
		'text/plain': 'TXT'
	};

	let range = $state('90d');
	let mode = $state('cumulative');

	let totalTypeBytes = $derived(
		originalTypeBreakdown.reduce((sum, t) => sum + (t.total_bytes ?? 0), 0)
	);
	let totalTypeCount = $derived(originalTypeBreakdown.reduce((sum, t) => sum + (t.count ?? 0), 0));
	let hasData = $derived(storageTrend.length > 0 && originalTypeBreakdown.length > 0);

	function parseDay(dayStr) {
		const [y, m, d] = String(dayStr).slice(0, 10).split('-').map(Number);
		return new Date(Date.UTC(y, m - 1, d));
	}

	function dayKey(date) {
		return date.toISOString().slice(0, 10);
	}

	function typeBreakdownLabel(mime) {
		if (TYPE_LABELS[mime]) return TYPE_LABELS[mime];
		const sub = (mime || '').split('/').pop() || 'FILE';
		return sub.toUpperCase();
	}

	let points = $derived.by(() => {
		if (!storageTrend.length) return [];
		const byKey = new Map(storageTrend.map((p) => [dayKey(parseDay(p.date)), p]));
		const firstDate = parseDay(storageTrend[0].date);
		const lastDate = parseDay(storageTrend[storageTrend.length - 1].date);
		const days = range === '30d' ? 30 : range === '90d' ? 90 : 365;
		const candidate = new Date(lastDate.getTime() - (days - 1) * DAY_MS);
		const start = candidate < firstDate ? firstDate : candidate;
		let cumulative = 0;
		for (const p of storageTrend) {
			if (parseDay(p.date) < start) cumulative = p.cumulative_bytes;
			else break;
		}
		const out = [];
		for (let t = start.getTime(); t <= lastDate.getTime(); t += DAY_MS) {
			const date = new Date(t);
			const key = dayKey(date);
			const point = byKey.get(key);
			if (point) cumulative = point.cumulative_bytes;
			out.push({
				date,
				key,
				daily_count: point?.daily_count ?? 0,
				daily_bytes: point?.daily_bytes ?? 0,
				cumulative_bytes: cumulative
			});
		}
		return out;
	});

	let addedBytes = $derived(points.reduce((sum, p) => sum + p.daily_bytes, 0));
	let addedDocs = $derived(points.reduce((sum, p) => sum + p.daily_count, 0));
	let rangeLabel = $derived(
		range === '30d'
			? 'the last 30 days'
			: range === '90d'
				? 'the last 90 days'
				: 'the last 365 days'
	);
	let summary = $derived(
		hasData
			? `${formatSize(totalTypeBytes)} across ${formatNumber(totalTypeCount)} documents`
			: 'No documents yet'
	);
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="storage-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<div>
			<h2 id="storage-title" class="text-base font-semibold text-parchment-200">Storage</h2>
			<p class="mt-0.5 text-xs text-parchment-500">{summary}</p>
		</div>
		<CollapseToggle {collapsed} controlsId="storage-body" {onToggleCollapse} />
	</div>

	{#if !collapsed}
		<div id="storage-body">
			{#if !hasData}
				<div class="flex flex-col items-center gap-1 px-4 py-7 text-center">
					<p class="text-sm font-medium text-parchment-300">No documents yet</p>
					<p class="text-xs text-parchment-500">
						Upload documents to see storage usage and trends.
					</p>
				</div>
			{:else}
				<div
					class="grid grid-cols-1 gap-5 px-4 pb-4 lg:grid-cols-[minmax(15rem,1fr)_minmax(0,2fr)]"
				>
					<div>
						<h3 class="text-xs font-semibold tracking-[0.08em] text-parchment-500 uppercase">
							By file type
						</h3>
						<div class="mt-2.5 flex flex-col gap-2.5">
							{#each originalTypeBreakdown as type, index (type.original_type)}
								{@const share = totalTypeBytes > 0 ? (type.total_bytes / totalTypeBytes) * 100 : 0}
								{@const color = TYPE_COLORS[index % TYPE_COLORS.length]}
								<div class="flex flex-col gap-1">
									<div class="flex items-baseline justify-between gap-2 text-xs">
										<span class="inline-flex items-center gap-1.5 text-parchment-200">
											<span
												class="size-2.5 shrink-0 rounded-sm"
												style="background: {color}"
												aria-hidden="true"
											></span>
											{typeBreakdownLabel(type.original_type)}
										</span>
										<span class="text-parchment-500 tabular-nums">
											{formatNumber(type.count)} docs · {formatSize(type.total_bytes)} · {share.toFixed(
												1
											)}%
										</span>
									</div>
									<div class="h-1.5 overflow-hidden rounded-full bg-clay-800">
										<div
											class="h-full rounded-full"
											style="width: {share}%; background: {color}"
										></div>
									</div>
								</div>
							{/each}
						</div>
					</div>

					<div>
						<div class="flex flex-wrap items-center justify-between gap-2">
							<h3 class="text-xs font-semibold tracking-[0.08em] text-parchment-500 uppercase">
								Storage trend
							</h3>
							<div class="flex flex-wrap gap-1.5">
								<div
									class="inline-flex overflow-hidden rounded border border-clay-800"
									role="group"
									aria-label="Time range"
								>
									{#each ['30d', '90d', '365d'] as r (r)}
										<button
											type="button"
											class="border-r border-clay-800 px-2 py-1 text-[0.6875rem] last:border-r-0 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none {range ===
											r
												? 'bg-gold-500/15 text-gold-300'
												: 'text-parchment-500 hover:bg-clay-800 hover:text-parchment-200'}"
											aria-pressed={range === r}
											onclick={() => (range = r)}
										>
											{r}
										</button>
									{/each}
								</div>
								<div
									class="inline-flex overflow-hidden rounded border border-clay-800"
									role="group"
									aria-label="Chart mode"
								>
									<button
										type="button"
										class="border-r border-clay-800 px-2 py-1 text-[0.6875rem] focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none {mode ===
										'cumulative'
											? 'bg-gold-500/15 text-gold-300'
											: 'text-parchment-500 hover:bg-clay-800 hover:text-parchment-200'}"
										aria-pressed={mode === 'cumulative'}
										onclick={() => (mode = 'cumulative')}
									>
										Cumulative
									</button>
									<button
										type="button"
										class="px-2 py-1 text-[0.6875rem] focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none {mode ===
										'daily'
											? 'bg-gold-500/15 text-gold-300'
											: 'text-parchment-500 hover:bg-clay-800 hover:text-parchment-200'}"
										aria-pressed={mode === 'daily'}
										onclick={() => (mode = 'daily')}
									>
										Daily
									</button>
								</div>
							</div>
						</div>
						<p class="mt-1.5 text-xs text-parchment-500">
							{formatSize(addedBytes)} added · {formatNumber(addedDocs)} documents in {rangeLabel}
						</p>
						<StorageTrendChart {points} {mode} />
					</div>
				</div>
			{/if}
		</div>
	{/if}
</section>
