<script>
	import { resolve } from '$app/paths';
	import { SvelteURLSearchParams } from 'svelte/reactivity';
	import CollapseToggle from '#lib/components/CollapseToggle.svelte';
	import { formatNumber } from '#lib/utils/html.js';

	let { analytics = null, collapsed = false, onToggleCollapse = () => {} } = $props();

	let expanded = $state({ tag: false, lang: false, type: false });

	function langLabel(lang) {
		if (!lang || lang === 'und') return 'Undetermined';
		return lang.toUpperCase();
	}

	function filterUrl(partial) {
		const params = new SvelteURLSearchParams();
		if (partial.language) params.set('lang', partial.language);
		if (partial.documentType) params.set('type', partial.documentType);
		for (const tag of partial.tags ?? []) params.append('tag', tag);
		return `/documents?${params.toString()}`;
	}

	const columns = $derived.by(() => [
		{
			key: 'tag',
			title: 'Top tags',
			accent: 'bg-gold-500',
			items: (analytics?.tag_frequency ?? []).map((item) => ({
				label: item.label,
				count: item.count,
				href: filterUrl({ tags: [item.label] })
			}))
		},
		{
			key: 'lang',
			title: 'Languages',
			accent: 'bg-lapis-400',
			items: (analytics?.language_distribution ?? []).map((item) => ({
				label: langLabel(item.label),
				count: item.count,
				href: filterUrl({ language: item.label })
			}))
		},
		{
			key: 'type',
			title: 'Document types',
			accent: 'bg-terracotta-400',
			items: (analytics?.document_type_distribution ?? []).map((item) => ({
				label: item.label,
				count: item.count,
				href: filterUrl({ documentType: item.label })
			}))
		}
	]);

	let hasAny = $derived(columns.some((col) => col.items.length > 0));
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="insights-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<div>
			<h2 id="insights-title" class="text-base font-semibold text-parchment-200">
				Library insights
			</h2>
			<p class="mt-0.5 text-xs text-parchment-500">
				Top tags, languages and document types over live documents
			</p>
		</div>
		<CollapseToggle {collapsed} controlsId="insights-body" {onToggleCollapse} />
	</div>

	{#if !collapsed}
		<div id="insights-body">
			{#if !hasAny}
				<p class="px-4 pb-4 text-[0.8125rem] text-parchment-500">
					No analytics yet — they appear once documents have tags, languages and types.
				</p>
			{:else}
				<div class="grid grid-cols-1 gap-5 px-4 pb-4 lg:grid-cols-3">
					{#each columns as col (col.key)}
						{@const items = col.items}
						{#if items.length > 0}
							{@const max = Math.max(...items.map((item) => item.count))}
							{@const visible = expanded[col.key] ? items : items.slice(0, 5)}
							<div class="min-w-0">
								<div class="mb-2 flex items-center justify-between gap-2">
									<h3 class="text-xs font-semibold tracking-[0.08em] text-parchment-500 uppercase">
										{col.title}
									</h3>
									{#if items.length > 5}
										<button
											type="button"
											class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
											aria-expanded={expanded[col.key]}
											onclick={() => (expanded[col.key] = !expanded[col.key])}
										>
											{expanded[col.key] ? 'Show fewer' : `Show all ${items.length}`}
										</button>
									{/if}
								</div>
								<div class="flex flex-col gap-0.5">
									{#each visible as item (item.label)}
										<a
											href={resolve(item.href)}
											title="{item.label}: {formatNumber(item.count)} documents"
											class="flex flex-col gap-1 rounded px-1.5 py-1 transition-colors hover:bg-clay-800 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
										>
											<span class="flex items-baseline justify-between gap-2 text-xs">
												<span class="truncate text-parchment-200">{item.label}</span>
												<span class="shrink-0 text-parchment-500 tabular-nums"
													>{formatNumber(item.count)}</span
												>
											</span>
											<span class="block h-1.5 overflow-hidden rounded-full bg-clay-800">
												<span
													class="block h-full rounded-full {col.accent}"
													style="width: {((item.count / max) * 100).toFixed(1)}%"
												></span>
											</span>
										</a>
									{/each}
								</div>
							</div>
						{/if}
					{/each}
				</div>
			{/if}
		</div>
	{/if}
</section>
