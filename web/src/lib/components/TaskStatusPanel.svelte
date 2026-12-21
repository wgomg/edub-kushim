<script>
	import { resolve } from '$app/paths';
	import { formatDuration, formatNumber } from '#lib/utils/html.js';
	import { statusTextClasses } from '#lib/utils/statusChip.js';

	let {
		waiting = 0,
		pending = 0,
		processing = 0,
		health = null,
		completed = 0,
		failed = 0,
		cancelled = 0,
		discarded = 0
	} = $props();

	const percentFormatter = new Intl.NumberFormat(undefined, {
		style: 'percent',
		maximumFractionDigits: 1
	});

	let completed7d = $derived(health?.completed_last_7d ?? 0);
	let total7d = $derived(completed7d + (health?.failed_last_7d ?? 0));
	let rate = $derived(total7d > 0 ? completed7d / total7d : null);
	let rateClass = $derived(
		rate == null
			? 'text-parchment-500'
			: rate > 0.9
				? 'text-emerald-400'
				: rate > 0.5
					? 'text-amber-400'
					: 'text-terracotta-400'
	);
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="task-status-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<h2 id="task-status-title" class="text-base font-semibold text-parchment-200">Task status</h2>
		<a
			href={resolve('/tasks')}
			class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
			>All tasks →</a
		>
	</div>

	<div class="grid grid-cols-1 gap-2.5 px-4 sm:grid-cols-3">
		<a
			href={resolve('/tasks?status=waiting')}
			class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/40 px-3 py-2.5 transition-colors hover:border-gold-500 hover:bg-clay-800/55 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
		>
			<span class="flex items-center gap-1.5 text-xs text-parchment-500">
				Waiting
				<span
					class="inline-flex size-4 cursor-help items-center justify-center rounded-full border border-clay-700 text-[0.5625rem] text-parchment-500"
					title="Successor task parked until its parent completes">?</span
				>
			</span>
			<span class="text-xl font-semibold {statusTextClasses('waiting')} tabular-nums"
				>{formatNumber(waiting)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">parked successors</span>
		</a>
		<a
			href={resolve('/tasks?status=pending')}
			class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/40 px-3 py-2.5 transition-colors hover:border-gold-500 hover:bg-clay-800/55 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
		>
			<span class="flex items-center gap-1.5 text-xs text-parchment-500">
				Pending
				<span
					class="inline-flex size-4 cursor-help items-center justify-center rounded-full border border-clay-700 text-[0.5625rem] text-parchment-500"
					title="Claimable tasks waiting for a worker">?</span
				>
			</span>
			<span class="text-xl font-semibold {statusTextClasses('pending')} tabular-nums"
				>{formatNumber(pending)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">claimable</span>
		</a>
		<a
			href={resolve('/tasks?status=processing')}
			class="flex flex-col gap-0.5 rounded-md border border-clay-800 bg-clay-950/40 px-3 py-2.5 transition-colors hover:border-gold-500 hover:bg-clay-800/55 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
		>
			<span class="flex items-center gap-1.5 text-xs text-parchment-500">
				Processing
				<span
					class="inline-flex size-4 cursor-help items-center justify-center rounded-full border border-clay-700 text-[0.5625rem] text-parchment-500"
					title="Tasks currently running">?</span
				>
			</span>
			<span class="text-xl font-semibold {statusTextClasses('processing')} tabular-nums"
				>{formatNumber(processing)}</span
			>
			<span class="text-[0.625rem] text-parchment-600">running now</span>
		</a>
	</div>

	<div class="grid grid-cols-1 gap-2.5 px-4 pt-3 pb-2 sm:grid-cols-2">
		<div class="flex flex-col gap-0.5 border-t border-clay-800/70 pt-2">
			<span class="text-[0.6875rem] text-parchment-500">Success rate (7d)</span>
			<span class="text-base font-semibold tabular-nums {rateClass}">
				{rate == null ? '—' : percentFormatter.format(rate)}
			</span>
			<span class="text-[0.6875rem] text-parchment-500">
				{#if total7d === 0}
					No tasks in the last 7 days
				{:else}
					{formatNumber(health?.completed_last_7d ?? 0)} completed · {formatNumber(
						health?.failed_last_7d ?? 0
					)} failed
				{/if}
			</span>
		</div>
		<div class="flex flex-col gap-0.5 border-t border-clay-800/70 pt-2">
			<span class="text-[0.6875rem] text-parchment-500">Avg duration (7d)</span>
			<span
				class="text-base font-semibold tabular-nums {completed7d === 0
					? 'text-parchment-500'
					: 'text-parchment-200'}"
			>
				{completed7d === 0 ? '—' : formatDuration(health?.avg_duration_ms ?? 0)}
			</span>
			<span class="text-[0.6875rem] text-parchment-500">
				{completed7d === 0 ? 'No completed tasks' : 'completed tasks'}
			</span>
		</div>
	</div>

	<details class="mx-4 mb-4 text-xs text-parchment-500">
		<summary class="cursor-pointer text-parchment-400 hover:text-parchment-200">
			All-time task counts
		</summary>
		<dl class="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
			<div class="rounded border border-clay-800 px-2 py-1.5">
				<dt class="text-[0.625rem] text-parchment-500">Completed</dt>
				<dd class="text-[0.8125rem] font-semibold text-parchment-300 tabular-nums">
					{formatNumber(completed)}
				</dd>
			</div>
			<div class="rounded border border-clay-800 px-2 py-1.5">
				<dt class="text-[0.625rem] text-parchment-500">Failed</dt>
				<dd class="text-[0.8125rem] font-semibold text-parchment-300 tabular-nums">
					{formatNumber(failed)}
				</dd>
			</div>
			<div class="rounded border border-clay-800 px-2 py-1.5">
				<dt class="text-[0.625rem] text-parchment-500">Cancelled</dt>
				<dd class="text-[0.8125rem] font-semibold text-parchment-300 tabular-nums">
					{formatNumber(cancelled)}
				</dd>
			</div>
			<div class="rounded border border-clay-800 px-2 py-1.5">
				<dt class="text-[0.625rem] text-parchment-500">Discarded</dt>
				<dd class="text-[0.8125rem] font-semibold text-parchment-300 tabular-nums">
					{formatNumber(discarded)}
				</dd>
			</div>
		</dl>
	</details>
</section>
