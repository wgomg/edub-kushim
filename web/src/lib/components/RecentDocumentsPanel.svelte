<script>
	import { resolve } from '$app/paths';
	import Icon from '#lib/components/Icon.svelte';
	import { formatDateTime, formatRelativeAgo, formatSize } from '#lib/utils/html.js';
	import { docIcon, typeLabel } from '#lib/utils/mime.js';

	let { docs = [], now = Date.now() } = $props();
</script>

<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="recent-docs-title">
	<div class="flex flex-wrap items-center justify-between gap-2 px-4 pt-3.5 pb-3">
		<h2 id="recent-docs-title" class="text-base font-semibold text-parchment-200">
			Recent documents
		</h2>
		<a
			href={resolve('/documents')}
			class="text-xs font-medium text-gold-500 hover:text-gold-400 hover:underline focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
			>View all →</a
		>
	</div>

	{#if docs.length === 0}
		<div class="flex flex-col items-center gap-1 px-4 py-7 text-center">
			<p class="text-sm font-medium text-parchment-300">No documents yet</p>
			<p class="text-xs text-parchment-500">Upload a document to start building the library.</p>
		</div>
	{:else}
		<div class="flex flex-col gap-0.5 px-2.5 pb-3">
			{#each docs as doc (doc.id)}
				{@const icon = docIcon(doc.original_type)}
				<a
					href={resolve(`/documents/${doc.id}`)}
					title={doc.title || 'Untitled'}
					class="flex min-w-0 items-center gap-2.5 rounded-md px-2 py-1.5 transition-colors hover:bg-clay-800 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
				>
					<Icon name={icon.name} size={18} class="shrink-0 {icon.colorClass}" />
					<span class="min-w-0 flex-1">
						<span class="block truncate text-[0.8125rem] text-parchment-200"
							>{doc.title || 'Untitled'}</span
						>
						<span class="block text-[0.6875rem] text-parchment-500">
							{typeLabel(doc.original_type)} · {formatSize(doc.file_size)} ·
							<span title={formatDateTime(doc.created_at)}
								>{formatRelativeAgo(doc.created_at, now)}</span
							>
						</span>
					</span>
				</a>
			{/each}
		</div>
	{/if}
</section>
