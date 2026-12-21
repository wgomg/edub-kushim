<script>
	import { resolve } from '$app/paths';
	import {
		formatDateTime,
		formatDuration,
		formatNumber,
		formatRelativeAgo
	} from '#lib/utils/html.js';
	import {
		batchStatusChipClasses,
		originBadgeClasses,
		statusBarClasses
	} from '#lib/utils/statusChip.js';

	let { recentBatches = [], now = Date.now() } = $props();

	let showAll = $state(false);

	const breakdownOrder = [
		'waiting',
		'pending',
		'processing',
		'completed',
		'failed',
		'cancelled',
		'discarded'
	];

	let visibleBatches = $derived(showAll ? recentBatches : recentBatches.slice(0, 5));

	function truncateId(id) {
		if (!id) return '';
		return id.length > 8 ? id.slice(0, 8) + '…' : id;
	}

	function statusBarSegments(batch) {
		const total = batch.total || 1;
		return breakdownOrder
			.filter((name) => (batch[name] ?? 0) > 0)
			.map((name) => ({
				name,
				count: batch[name],
				width: (batch[name] / total) * 100,
				class: statusBarClasses(name)
			}));
	}

	function breakdownLabel(batch) {
		const parts = breakdownOrder
			.filter((name) => (batch[name] ?? 0) > 0)
			.map((name) => `${batch[name]} ${name}`);
		return `${batch.total} tasks: ${parts.join(', ')}`;
	}
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="batches-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<h2 id="batches-title" class="text-base font-semibold text-parchment-200">Recent batches</h2>
		<a
			href={resolve('/tasks')}
			class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
			>View all batches →</a
		>
	</div>

	{#if recentBatches.length === 0}
		<div class="flex flex-col items-center gap-1 px-4 py-7 text-center">
			<p class="text-sm font-medium text-parchment-300">No batches yet</p>
			<p class="text-xs text-parchment-500">
				Upload a document to create the first processing batch.
			</p>
		</div>
	{:else}
		<div class="flex flex-wrap gap-x-3 gap-y-1.5 px-4 pb-2.5 text-[0.6875rem] text-parchment-500">
			{#each breakdownOrder as name (name)}
				<span class="inline-flex items-center gap-1.5">
					<span class="size-2 rounded-full {statusBarClasses(name)}" aria-hidden="true"></span>
					{name.charAt(0).toUpperCase() + name.slice(1)}
				</span>
			{/each}
		</div>

		<div class="overflow-x-auto px-1 pb-1">
			<table class="w-full text-sm">
				<thead>
					<tr class="border-b border-clay-800 text-left text-parchment-500">
						<th class="px-3 py-2.5 font-medium" scope="col">Batch</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Source</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Created</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Status</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Task breakdown</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Duration</th>
						<th class="px-3 py-2.5 font-medium" scope="col">Owner</th>
					</tr>
				</thead>
				<tbody>
					{#each visibleBatches as batch (batch.batch_id)}
						<tr class="border-b border-clay-800/50 hover:bg-clay-800/50">
							<td class="px-3 py-2.5">
								<a
									href={resolve(`tasks?batch=${batch.batch_id}`)}
									title={batch.batch_id}
									class="font-mono text-xs text-gold-500 hover:text-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
								>
									{truncateId(batch.batch_id)}
								</a>
							</td>
							<td class="px-3 py-2.5">
								<span
									class="inline-block rounded-full px-2 py-0.5 text-xs font-medium {originBadgeClasses(
										batch.origin
									)}"
								>
									{batch.origin || '—'}
								</span>
								{#if batch.schedule}
									<span class="ml-1 font-mono text-xs text-parchment-500">{batch.schedule}</span>
								{/if}
							</td>
							<td class="px-3 py-2.5 whitespace-nowrap text-parchment-400">
								<span title={formatDateTime(batch.created_at)}
									>{formatRelativeAgo(batch.created_at, now)}</span
								>
							</td>
							<td class="px-3 py-2.5">
								<span
									class="inline-block rounded-full px-2 py-0.5 text-xs font-medium {batchStatusChipClasses(
										batch.status
									)}"
								>
									{batch.status || '—'}
								</span>
							</td>
							<td class="px-3 py-2.5">
								<div class="flex items-center gap-2">
									<div
										class="flex h-2 w-28 overflow-hidden rounded-full bg-clay-800 sm:w-36"
										role="img"
										aria-label={breakdownLabel(batch)}
									>
										{#each statusBarSegments(batch) as seg (seg.name)}
											<div
												class="{seg.class} h-full min-w-0.5 transition-[width] motion-reduce:transition-none"
												style="width: {seg.width}%"
												title="{seg.count} {seg.name}"
											></div>
										{/each}
									</div>
									<span class="text-[0.6875rem] text-parchment-500 tabular-nums">
										{formatNumber(batch.total)}
									</span>
								</div>
							</td>
							<td class="px-3 py-2.5 text-parchment-400 tabular-nums">
								{formatDuration(batch.duration_ms)}
							</td>
							<td class="px-3 py-2.5">
								{#if batch.orphaned}
									<span
										class="inline-block rounded-full bg-terracotta-500/20 px-2 py-0.5 text-xs font-medium text-terracotta-400"
									>
										orphan
									</span>
								{:else if batch.owner_state === 'live'}
									<span
										class="inline-block rounded-full bg-emerald-500/20 px-2 py-0.5 text-xs font-medium text-emerald-400"
									>
										live
									</span>
								{:else if batch.owner_state === 'stale'}
									<span
										class="inline-block rounded-full bg-amber-400/20 px-2 py-0.5 text-xs font-medium text-amber-400"
									>
										stale
									</span>
								{:else}
									<span class="text-parchment-500">—</span>
								{/if}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>

		{#if recentBatches.length > 5}
			<div class="px-4 pb-3.5">
				<button
					type="button"
					class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
					aria-expanded={showAll}
					onclick={() => (showAll = !showAll)}
				>
					{showAll ? 'Show fewer' : `Show all ${recentBatches.length} batches`}
				</button>
			</div>
		{/if}
	{/if}
</section>
