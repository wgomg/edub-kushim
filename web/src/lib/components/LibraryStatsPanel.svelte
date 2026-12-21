<script>
	import { resolve } from '$app/paths';
	import { formatNumber, formatSize } from '#lib/utils/html.js';

	let {
		totalFiles = 0,
		inboxFiles = 0,
		originalsBytes = 0,
		processedBytes = 0,
		avgFileSizeBytes = 0,
		totalPages = 0,
		totalWords = 0
	} = $props();

	let delta = $derived(originalsBytes - processedBytes);
	let processedHint = $derived.by(() => {
		if (originalsBytes > 0 && processedBytes > 0) {
			if (delta > 0) {
				const pct = (delta / originalsBytes) * 100;
				return {
					text: `−${formatSize(delta)} (${pct.toFixed(1)}% smaller)`,
					class: 'text-emerald-400'
				};
			}
			if (delta < 0) {
				return { text: `+${formatSize(Math.abs(delta))} larger`, class: 'text-amber-400' };
			}
			return { text: 'same as originals', class: '' };
		}
		return { text: 'searchable output', class: '' };
	});
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="library-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<h2 id="library-title" class="text-base font-semibold text-parchment-200">
			Library at a glance
		</h2>
		<a
			href={resolve('/documents')}
			class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
			>Documents →</a
		>
	</div>
	<div class="grid grid-cols-2 gap-2 px-4 pb-4">
		<a
			href={resolve('/documents')}
			class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2 transition-colors hover:border-gold-500 hover:bg-clay-800/55 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
		>
			<span class="text-[0.6875rem] text-parchment-500">Documents</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatNumber(totalFiles)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">live in library</span>
		</a>
		<div
			class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2"
			title="Supported files waiting in the consumption directory"
		>
			<span class="text-[0.6875rem] text-parchment-500">Inbox files</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatNumber(inboxFiles)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">in consumption dir</span>
		</div>
		<div class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2">
			<span class="text-[0.6875rem] text-parchment-500">Originals size</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatSize(originalsBytes)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">original uploads</span>
		</div>
		<div class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2">
			<span class="text-[0.6875rem] text-parchment-500">Processed size</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatSize(processedBytes)}</span
			>
			<span class="text-[0.625rem] {processedHint.class}">{processedHint.text}</span>
		</div>
		<div class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2">
			<span class="text-[0.6875rem] text-parchment-500">Avg size</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatSize(avgFileSizeBytes)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">per document</span>
		</div>
		<div class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2">
			<span class="text-[0.6875rem] text-parchment-500">Pages</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatNumber(totalPages)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">extracted pages</span>
		</div>
		<div
			class="col-span-2 flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/35 px-2.5 py-2"
		>
			<span class="text-[0.6875rem] text-parchment-500">Words</span>
			<span class="text-base font-semibold text-parchment-200 tabular-nums"
				>{formatNumber(totalWords)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">extracted words</span>
		</div>
	</div>
</section>
