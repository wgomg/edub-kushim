<script>
	import { resolve } from '$app/paths';
	import * as authStore from '#lib/stores/authStore.svelte.js';
	import { formatNumber } from '#lib/utils/html.js';

	let {
		analytics = null,
		processingHealth = null,
		reviewQueues = null,
		matcherOnline = null
	} = $props();

	let canAdmin = $derived(!authStore.authEnabled() || authStore.isAdmin());
	let canEditor = $derived(!authStore.authEnabled() || authStore.isEditor());

	function roleAllowed(role) {
		if (!role) return true;
		if (role === 'admin') return canAdmin;
		if (role === 'editor') return canEditor;
		return true;
	}

	function roleLabel(role) {
		return role === 'editor' ? 'editor or admin' : role;
	}

	let groups = $derived.by(() => {
		const pipeline = [
			{
				label: 'Missing tools',
				count: processingHealth?.missing_tools ?? 0,
				severity: 'danger',
				href: 'settings/processing',
				role: 'admin',
				hint: 'Required tools are missing — document consumption is paused.'
			},
			...(matcherOnline === false
				? [
						{
							label: 'Matcher offline',
							count: 1,
							severity: 'danger',
							href: 'logs',
							role: 'admin',
							hint: 'kushim hugot is unreachable — tag CRUD returns 503 and enrichment falls back to LLM tags.'
						}
					]
				: []),
			{
				label: 'Orphaned batches',
				count: processingHealth?.orphaned_batches ?? 0,
				severity: 'warn',
				href: 'tasks',
				hint: 'Active batches with no live owner. The queue daemon may be down or a worker crashed.'
			},
			{
				label: 'Failed tasks (7d)',
				count: processingHealth?.failed_last_7d ?? 0,
				severity: 'danger',
				href: 'tasks?status=failed',
				hint: 'Tasks that failed in the last 7 days.'
			}
		];
		const queues = [
			{
				label: 'Duplicate pairs',
				count: reviewQueues?.duplicates_open_pairs ?? 0,
				severity: 'warn',
				href: 'documents/duplicates',
				role: 'editor',
				hint: 'Candidate duplicate pairs waiting for a keep decision.'
			},
			{
				label: 'Provisional tags',
				count: reviewQueues?.provisional_tags ?? 0,
				severity: 'warn',
				href: 'tags#provisional',
				hint: 'New tag candidates waiting for review.'
			},
			{
				label: 'Orphaned files',
				count: reviewQueues?.orphaned_files ?? 0,
				severity: 'warn',
				href: 'documents/orphaned?tab=orphaned',
				role: 'editor',
				hint: 'Files in storage with no document row.'
			},
			{
				label: 'Errored files',
				count: reviewQueues?.errored_files ?? 0,
				severity: 'danger',
				href: 'documents/orphaned?tab=errored',
				role: 'editor',
				hint: 'Quarantined files whose processing failed.'
			},
			{
				label: 'Trash',
				count: reviewQueues?.trash ?? 0,
				severity: 'info',
				href: 'trash',
				role: 'editor',
				hint: 'Soft-deleted documents still recoverable.'
			}
		];
		const metadata = [
			{
				label: 'Missing language',
				count: analytics?.missing_language_count ?? 0,
				severity: 'warn',
				href: 'documents?missing=lang',
				hint: 'Documents without a detected language.'
			},
			{
				label: 'Missing type',
				count: analytics?.missing_type_count ?? 0,
				severity: 'warn',
				href: 'documents?missing=type',
				hint: 'Documents without a document type.'
			},
			{
				label: 'Untagged',
				count: analytics?.missing_tags_count ?? 0,
				severity: 'warn',
				href: 'documents?missing=tags',
				hint: 'Documents without any tag.'
			}
		];
		return [
			{ title: 'Pipeline', items: pipeline },
			{ title: 'Review queues', items: queues },
			{ title: 'Metadata gaps', items: metadata }
		].map((group) => ({ ...group, items: group.items.filter((item) => item.count > 0) }));
	});

	let totalItems = $derived(
		groups.reduce((sum, group) => sum + group.items.reduce((s, item) => s + item.count, 0), 0)
	);
	let lockedItems = $derived(
		groups.flatMap((group) => group.items.filter((item) => !roleAllowed(item.role)))
	);
	let lockedCount = $derived(lockedItems.length);
	let lockedNote = $derived.by(() => {
		if (lockedCount === 0) return '';
		const roles = [...new Set(lockedItems.map((item) => roleLabel(item.role)))];
		const requirement =
			roles.length === 1
				? `${roles[0]} access`
				: 'admin access for some items and editor or admin access for the rest';
		return `${lockedCount} item${lockedCount === 1 ? '' : 's'} locked — requires ${requirement}.`;
	});
</script>

{#if totalItems === 0}
	<section
		class="flex items-center gap-3 rounded-lg border border-emerald-500/25 bg-emerald-500/5 px-4 py-3"
		aria-label="Attention summary"
	>
		<span
			class="inline-flex size-6 shrink-0 items-center justify-center rounded-full bg-emerald-500/15 text-emerald-400"
		>
			<svg
				class="size-4"
				viewBox="0 0 16 16"
				fill="none"
				stroke="currentColor"
				stroke-width="1.4"
				stroke-linecap="round"
				stroke-linejoin="round"
				aria-hidden="true"
			>
				<path d="m3.5 8.5 3 3 6-7" />
			</svg>
		</span>
		<div>
			<p class="text-sm font-medium text-parchment-200">All clear</p>
			<p class="text-xs text-parchment-500">Nothing needs attention right now.</p>
		</div>
	</section>
{:else}
	<section class="rounded-lg border border-clay-800 bg-clay-900" aria-labelledby="attention-title">
		<div
			class="flex flex-wrap items-center justify-between gap-2 border-b border-clay-800/60 px-4 py-3"
		>
			<div class="flex items-center gap-2">
				<h2 id="attention-title" class="text-base font-semibold text-parchment-200">
					Needs attention
				</h2>
				<span
					class="inline-flex items-center rounded-full bg-clay-800 px-2 py-0.5 text-[0.6875rem] font-semibold text-parchment-300 tabular-nums"
				>
					{formatNumber(totalItems)} open
				</span>
			</div>
			{#if lockedCount > 0}
				<p class="text-[0.6875rem] text-parchment-500">{lockedNote}</p>
			{/if}
		</div>
		<div class="grid grid-cols-1 gap-4 px-4 py-4 md:grid-cols-3">
			{#each groups.filter((g) => g.items.length > 0) as group (group.title)}
				<div>
					<h3
						class="mb-2 text-[0.6875rem] font-semibold tracking-[0.08em] text-parchment-500 uppercase"
					>
						{group.title}
					</h3>
					<div class="flex flex-col gap-1.5">
						{#each group.items as item (item.label)}
							{#if roleAllowed(item.role)}
								<a
									href={resolve(item.href)}
									title={item.hint}
									class="flex items-center gap-2 rounded-md border border-clay-800 bg-clay-950/45 px-2.5 py-1.5 text-[0.8125rem] text-parchment-200 transition-colors hover:border-gold-500 hover:bg-clay-800/60 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
								>
									<span
										class="size-1.5 shrink-0 rounded-full {item.severity === 'danger'
											? 'bg-terracotta-400'
											: item.severity === 'warn'
												? 'bg-gold-400'
												: 'bg-lapis-400'}"
										aria-hidden="true"
									></span>
									<span class="min-w-0 flex-1 truncate">{item.label}</span>
									<span
										class="shrink-0 rounded-full bg-clay-800 px-1.5 py-0.5 text-[0.6875rem] font-semibold tabular-nums {item.severity ===
										'danger'
											? 'text-terracotta-300'
											: 'text-parchment-300'}"
									>
										{formatNumber(item.count)}
									</span>
									<span class="text-xs text-parchment-500" aria-hidden="true">→</span>
								</a>
							{:else}
								<span
									title="{item.hint} — requires {roleLabel(item.role)} access"
									class="flex cursor-default items-center gap-2 rounded-md border border-dashed border-clay-800 bg-clay-950/30 px-2.5 py-1.5 text-[0.8125rem] text-parchment-200 opacity-70"
								>
									<span
										class="size-1.5 shrink-0 rounded-full {item.severity === 'danger'
											? 'bg-terracotta-400'
											: item.severity === 'warn'
												? 'bg-gold-400'
												: 'bg-lapis-400'}"
										aria-hidden="true"
									></span>
									<span class="min-w-0 flex-1 truncate">{item.label}</span>
									<span
										class="shrink-0 rounded-full bg-clay-800 px-1.5 py-0.5 text-[0.6875rem] font-semibold tabular-nums {item.severity ===
										'danger'
											? 'text-terracotta-300'
											: 'text-parchment-300'}"
									>
										{formatNumber(item.count)}
									</span>
									<span
										class="text-parchment-600"
										aria-label="Requires {roleLabel(item.role)} access"
									>
										<svg
											class="size-3"
											viewBox="0 0 16 16"
											fill="none"
											stroke="currentColor"
											stroke-width="1.4"
											stroke-linecap="round"
											stroke-linejoin="round"
											aria-hidden="true"
										>
											<rect x="3.5" y="7" width="9" height="6.5" rx="1.2" />
											<path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2" />
										</svg>
									</span>
								</span>
							{/if}
						{/each}
					</div>
				</div>
			{/each}
		</div>
	</section>
{/if}
