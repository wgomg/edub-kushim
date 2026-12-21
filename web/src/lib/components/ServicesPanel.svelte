<script>
	let { matcherOnline = null, missingTools = 0 } = $props();

	let consumptionPaused = $derived(missingTools > 0);
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="services-title">
	<div class="px-4 pt-3.5 pb-3">
		<h2 id="services-title" class="text-base font-semibold text-parchment-200">Services</h2>
	</div>
	<div class="flex flex-col px-4 pb-3.5">
		{#if matcherOnline !== null}
			<div class="flex items-start justify-between gap-3 py-2">
				<div>
					<span class="text-[0.8125rem] text-parchment-300">
						Tag matcher <span class="font-mono text-xs text-parchment-500">kushim hugot</span>
					</span>
					<span class="mt-0.5 block text-[0.6875rem] text-parchment-500">
						{matcherOnline
							? 'Tag CRUD available'
							: 'Tag CRUD returns 503; enrichment falls back to LLM tags'}
					</span>
				</div>
				<span
					class="inline-flex shrink-0 items-center gap-1.5 text-[0.6875rem] font-medium {matcherOnline
						? 'text-emerald-400'
						: 'text-terracotta-400'}"
				>
					<span
						class="size-1.5 rounded-full bg-current {matcherOnline ? '' : 'animate-pulse'}"
						aria-hidden="true"
					></span>
					{matcherOnline ? 'online' : 'offline'}
				</span>
			</div>
		{/if}
		<div
			class="flex items-start justify-between gap-3 {matcherOnline !== null
				? 'border-t border-clay-800/60'
				: ''} py-2"
		>
			<div>
				<span class="text-[0.8125rem] text-parchment-300">Document consumption</span>
				<span class="mt-0.5 block text-[0.6875rem] text-parchment-500">
					{consumptionPaused
						? `${missingTools} required ${missingTools === 1 ? 'tool' : 'tools'} missing`
						: 'All required tools available'}
				</span>
			</div>
			<span
				class="inline-flex shrink-0 items-center gap-1.5 text-[0.6875rem] font-medium {consumptionPaused
					? 'text-amber-400'
					: 'text-emerald-400'}"
			>
				<span class="size-1.5 rounded-full bg-current" aria-hidden="true"></span>
				{consumptionPaused ? 'paused' : 'active'}
			</span>
		</div>
	</div>
</section>
