<script>
	import { SvelteSet } from 'svelte/reactivity';
	import { resolve } from '$app/paths';
	import { api } from '#lib/api.js';
	import Icon from '#lib/components/Icon.svelte';
	import SlideOver from '#lib/components/SlideOver.svelte';
	import TagDefinitionPanel from '#lib/components/tags/TagDefinitionPanel.svelte';
	import { createListQuery, listWindow } from '#lib/list/listQuery.svelte.js';
	import { QueryDraft } from '#lib/list/queryDraft.svelte.js';
	import { confirmStore } from '#lib/stores/confirmStore.svelte.js';
	import { toastStore } from '#lib/stores/toastStore.svelte.js';
	import * as authStore from '#lib/stores/authStore.svelte.js';
	import { formatDate, formatNumber } from '#lib/utils/html.js';

	let { onchanged = null } = $props();

	let running = $state(false);
	let acting = $state(null);
	let helpOpen = $state(false);
	let defineOpen = $state(false);
	let defineTerm = $state('');
	let cardsEl = $state(null);
	let overflowById = $state({});
	let overflowCache = {};

	const expandedCards = new SvelteSet();
	const expandedTags = new SvelteSet();
	const registeredNames = new SvelteSet();

	const classOptions = [
		{ value: '', label: 'All' },
		{ value: 'gray', label: 'Gray' },
		{ value: 'missing', label: 'Missing' }
	];
	const sourceOptions = [
		{ value: '', label: 'All' },
		{ value: 'trigger', label: 'Trigger' },
		{ value: 'lexical', label: 'Lexical' }
	];

	const classTips = {
		missing:
			'The audit judged the tag applies, but it is not in the vocabulary yet — Create value registers it provisionally.',
		gray: 'The audit could not decide and left it for review — Apply attaches it or Dismiss records that it does not apply.'
	};
	const sourceTips = {
		trigger: 'The semantic matcher’s strong band proposed the tag.',
		lexical: 'A weaker matcher hit confirmed by a literal text match.'
	};

	const chipLabel =
		'mr-0.5 text-[0.59375rem] font-semibold tracking-[0.09em] text-parchment-600 uppercase';
	const chipIdle =
		'rounded-md border border-clay-700 px-2 py-0.5 text-xs text-parchment-400 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const chipActive =
		'rounded-md border border-gold-500 bg-gold-500 px-2 py-0.5 text-xs font-semibold text-clay-950 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const pillBase =
		'inline-flex items-center rounded-full px-2 py-0.5 text-[0.6875rem] leading-[1.4] whitespace-nowrap';
	const pillGray = `${pillBase} bg-amber-600/20 text-amber-400`;
	const pillMissing = `${pillBase} bg-terracotta-500/25 text-terracotta-200`;
	const pillSource =
		'inline-flex items-center rounded-full border border-clay-700 px-2 py-0.5 text-[0.6875rem] leading-[1.4] whitespace-nowrap text-parchment-400';
	const pillDup =
		'inline-flex items-center rounded-full border border-amber-400/45 px-2 py-0.5 text-[0.6875rem] leading-[1.4] font-medium whitespace-nowrap text-amber-400';
	const pillCurrent =
		'inline-flex items-center rounded-full bg-clay-800 px-2 py-0.5 text-[0.6875rem] leading-[1.4] text-parchment-300';
	const btnApply =
		'rounded-md border border-gold-500/55 bg-gold-500/10 px-2.5 py-1 text-xs font-medium text-gold-300 hover:bg-gold-500/20 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnDismiss =
		'rounded-md border border-clay-700 px-2.5 py-1 text-xs text-parchment-400 hover:border-terracotta-500 hover:bg-terracotta-500/10 hover:text-terracotta-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnCreate =
		'rounded-md border border-lapis-600 bg-lapis-600/10 px-2.5 py-1 text-xs font-medium text-lapis-300 hover:bg-lapis-600/20 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnHelp =
		'inline-flex items-center gap-1.5 rounded-lg border border-clay-700 px-2.5 py-1 text-xs font-medium text-parchment-300 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const cardToggle =
		'inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md border border-clay-700 text-parchment-500 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const pagerButton =
		'rounded-md border border-clay-700 px-2.5 py-1 text-parchment-400 hover:border-gold-500 hover:text-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const linkButton =
		'bg-transparent p-0 text-parchment-400 underline underline-offset-[3px] hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const flagName =
		'cursor-pointer border-none bg-transparent p-0 text-left text-sm font-medium text-parchment-200 underline decoration-dotted decoration-parchment-500/50 underline-offset-[3px] hover:text-lapis-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const sectionLabel =
		'text-[0.59375rem] font-semibold tracking-[0.09em] text-parchment-600 uppercase';

	async function fetchCards({ limit, offset, query, signal }) {
		const data = await api.tags.auditFlags(limit, offset, {
			q: query.q,
			class: query.class,
			source: query.source,
			signal
		});
		if (!data) throw new Error('Failed to load coverage flags');
		return {
			items: data.results ?? [],
			total: data.total ?? null,
			totalFlags: data.total_flags ?? null
		};
	}

	const cards = createListQuery({
		fetcher: fetchCards,
		defaults: {
			q: '',
			class: '',
			source: '',
			page: 0,
			pageSize: 25,
			sortBy: '',
			sortOrder: 'desc'
		},
		keyField: 'document_id'
	});

	const draft = new QueryDraft(cards);

	const rows = $derived(cards.rows);
	const query = $derived(cards.query);
	const totalDocs = $derived(cards.total ?? 0);
	const totalFlags = $derived(cards.data?.totalFlags ?? 0);
	const isFiltered = $derived(query.q !== '' || query.class !== '' || query.source !== '');
	const canModerate = $derived(!authStore.authEnabled() || authStore.isEditor());
	const pageCount = $derived(totalDocs > 0 ? Math.ceil(totalDocs / query.pageSize) : 0);
	const pager = $derived(
		listWindow({
			page: query.page,
			pageSize: query.pageSize,
			rowCount: rows.length,
			total: totalDocs
		})
	);

	$effect(() => {
		void rows;
		void expandedTags.size;
		void expandedCards.size;
		measureTagOverflow();
	});

	$effect(() => {
		let frame = 0;
		const onResize = () => {
			if (frame) return;
			frame = requestAnimationFrame(() => {
				frame = 0;
				measureTagOverflow();
			});
		};
		window.addEventListener('resize', onResize);
		return () => {
			window.removeEventListener('resize', onResize);
			if (frame) cancelAnimationFrame(frame);
		};
	});

	function measureTagOverflow() {
		const next = {};
		if (cardsEl) {
			for (const wrap of cardsEl.querySelectorAll('[data-current-tags]')) {
				const item = wrap.closest('[data-doc-id]');
				if (!item) continue;
				const docId = Number(item.dataset.docId);
				if (expandedTags.has(docId)) {
					next[docId] = true;
					continue;
				}
				next[docId] = wrap.scrollHeight > wrap.clientHeight + 1;
			}
		}
		if (JSON.stringify(next) !== JSON.stringify(overflowCache)) {
			overflowCache = next;
			overflowById = next;
		}
	}

	function toggleCard(docId) {
		if (expandedCards.has(docId)) expandedCards.delete(docId);
		else expandedCards.add(docId);
	}

	function toggleTags(docId) {
		if (expandedTags.has(docId)) expandedTags.delete(docId);
		else expandedTags.add(docId);
	}

	function openDefinition(term) {
		defineTerm = term;
		defineOpen = true;
	}

	function clearFilters() {
		cards.update({ q: '', class: '', source: '' });
	}

	async function runAudit() {
		running = true;
		try {
			const result = await api.tags.reevaluateAudit();
			if (result.ok) {
				toastStore.success('Coverage audit queued');
				cards.reload();
			} else {
				toastStore.error('Failed to queue the coverage audit');
			}
		} finally {
			running = false;
		}
	}

	async function applyOne(card, flag) {
		if (acting !== null) return;
		acting = `${card.document_id}:${flag.tag_name}`;
		const result = await api.tags.applyAuditFlag({
			document_id: card.document_id,
			tag_name: flag.tag_name
		});
		acting = null;
		if (result.ok) {
			toastStore.success(`Applied "${flag.tag_name}"`);
			cards.reload({ silent: true });
			if (onchanged) onchanged();
		} else {
			toastStore.error('Failed to apply the coverage flag');
		}
	}

	async function dismissOne(card, flag) {
		const ok = await confirmStore.confirm({
			title: 'Dismiss coverage flag',
			message: `Record that "${flag.tag_name}" does not apply to "${card.document_title}"?`
		});
		if (!ok || acting !== null) return;
		acting = `${card.document_id}:${flag.tag_name}`;
		const result = await api.tags.dismissAuditFlag({
			document_id: card.document_id,
			tag_name: flag.tag_name
		});
		acting = null;
		if (result.ok) {
			toastStore.success(`Dismissed "${flag.tag_name}"`);
			cards.reload({ silent: true });
			if (onchanged) onchanged();
		} else {
			toastStore.error('Failed to dismiss the coverage flag');
		}
	}

	async function applyAll(card) {
		const targets = card.flags.filter((flag) => flag.class === 'gray');
		if (targets.length === 0 || acting !== null) return;
		acting = `${card.document_id}:*`;
		const results = await Promise.allSettled(
			targets.map((flag) =>
				api.tags.applyAuditFlag({ document_id: card.document_id, tag_name: flag.tag_name })
			)
		);
		acting = null;
		const succeeded = results.filter((r) => r.status === 'fulfilled' && r.value?.ok).length;
		const failed = targets.length - succeeded;
		if (failed === 0) {
			toastStore.success(
				targets.length === 1 ? `Applied "${targets[0].tag_name}"` : `Applied ${targets.length} tags`
			);
		} else if (succeeded === 0) {
			toastStore.error(`Failed to apply ${failed} coverage flag${failed === 1 ? '' : 's'}`);
		} else {
			toastStore.error(`Applied ${succeeded} of ${targets.length} — ${failed} failed`);
		}
		cards.reload({ silent: true });
		if (succeeded > 0 && onchanged) onchanged();
	}

	async function dismissAll(card) {
		const targets = card.flags.filter((flag) => flag.class === 'gray');
		if (targets.length === 0 || acting !== null) return;
		const names = targets.map((flag) => flag.tag_name).join(', ');
		const ok = await confirmStore.confirm({
			title: 'Dismiss coverage flags',
			message:
				targets.length === 1
					? `Record that "${targets[0].tag_name}" does not apply to "${card.document_title}"?`
					: `Record that these ${targets.length} proposed tags do not apply to "${card.document_title}"? (${names})`
		});
		if (!ok || acting !== null) return;
		acting = `${card.document_id}:*`;
		const results = await Promise.allSettled(
			targets.map((flag) =>
				api.tags.dismissAuditFlag({ document_id: card.document_id, tag_name: flag.tag_name })
			)
		);
		acting = null;
		const succeeded = results.filter((r) => r.status === 'fulfilled' && r.value?.ok).length;
		const failed = targets.length - succeeded;
		if (failed === 0) {
			toastStore.success(
				targets.length === 1
					? `Dismissed "${targets[0].tag_name}"`
					: `Dismissed ${targets.length} tags`
			);
		} else if (succeeded === 0) {
			toastStore.error(`Failed to dismiss ${failed} coverage flag${failed === 1 ? '' : 's'}`);
		} else {
			toastStore.error(`Dismissed ${succeeded} of ${targets.length} — ${failed} failed`);
		}
		cards.reload({ silent: true });
		if (succeeded > 0 && onchanged) onchanged();
	}

	async function createValue(flag) {
		if (acting !== null) return;
		acting = `create:${flag.tag_name}`;
		const result = await api.tags.createAuditValue({ tag_name: flag.tag_name });
		acting = null;
		if (result.ok) {
			toastStore.success(`Registered "${flag.tag_name}" provisionally`);
			registeredNames.add(flag.tag_name.toLowerCase());
			cards.reload({ silent: true });
		} else {
			toastStore.error('Failed to create the value');
		}
	}
</script>

<div class="mb-4 flex flex-wrap items-center gap-3">
	<button
		type="button"
		onclick={runAudit}
		disabled={running}
		class="rounded-md bg-gold-500 px-3 py-1.5 text-xs font-medium text-clay-950 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50"
	>
		{running ? 'Queueing…' : 'Run coverage audit'}
	</button>
	<button
		type="button"
		class={btnHelp}
		title="Open the coverage review guide"
		onclick={() => (helpOpen = true)}
	>
		<Icon name="help" size={14} />
		Help
	</button>
	<span class="ms-auto text-[0.8125rem] text-parchment-500 tabular-nums">
		<b class="font-semibold text-parchment-300">{formatNumber(totalDocs)}</b>
		document{totalDocs === 1 ? '' : 's'} ·
		<b class="font-semibold text-parchment-300">{formatNumber(totalFlags)}</b>
		open flag{totalFlags === 1 ? '' : 's'}{#if isFiltered}
			· filtered{/if}
	</span>
</div>

<p class="mb-4 max-w-3xl text-[0.8125rem] text-parchment-500">
	Documents the coverage audit flagged for a missing tag. Each card shows the document's current
	tags beside the audit's proposals; Apply attaches a tag, Dismiss records that it does not apply,
	and Create value registers a missing name provisionally.
</p>

<div class="mb-4 flex flex-wrap items-center gap-3">
	<label for="coverage-filter" class="sr-only">Filter by tag name</label>
	<input
		id="coverage-filter"
		name="coverage-filter"
		type="text"
		bind:value={draft.value}
		oninput={draft.markEdited}
		onfocus={draft.focus}
		onblur={draft.blur}
		autocomplete="off"
		placeholder="Filter by tag name…"
		class="w-full max-w-xs rounded-md border border-clay-700 bg-clay-900 px-3 py-1.5 text-sm text-parchment-200 placeholder-parchment-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
	/>
	<div class="flex flex-wrap items-center gap-1.5" role="group" aria-label="Class filter">
		<span class={chipLabel}>Class</span>
		{#each classOptions as option (option.value)}
			<button
				type="button"
				class={query.class === option.value ? chipActive : chipIdle}
				aria-pressed={query.class === option.value}
				onclick={() => cards.update({ class: option.value })}
			>
				{option.label}
			</button>
		{/each}
	</div>
	<div class="flex flex-wrap items-center gap-1.5" role="group" aria-label="Source filter">
		<span class={chipLabel}>Source</span>
		{#each sourceOptions as option (option.value)}
			<button
				type="button"
				class={query.source === option.value ? chipActive : chipIdle}
				aria-pressed={query.source === option.value}
				onclick={() => cards.update({ source: option.value })}
			>
				{option.label}
			</button>
		{/each}
	</div>
</div>

{#if cards.loading && rows.length === 0}
	<p class="text-[0.8125rem] text-parchment-500">Loading coverage flags…</p>
{:else if cards.error}
	<p class="text-[0.8125rem] text-terracotta-500" role="alert">{cards.error}</p>
{:else if rows.length === 0}
	<div
		class="rounded-lg border border-dashed border-clay-800 px-4 py-12 text-center text-[0.8125rem] text-parchment-500"
	>
		{#if isFiltered}
			<p>
				No flags match the current filters.
				<button type="button" class={linkButton} onclick={clearFilters}>Clear filters</button>
			</p>
		{:else}
			<p>
				<span
					class="mr-1.5 inline-block h-[0.45rem] w-[0.45rem] rounded-full bg-emerald-400"
					aria-hidden="true"
				></span>
				<b class="font-semibold text-parchment-300">Queue is clear.</b>
				No open coverage flags.
			</p>
		{/if}
	</div>
{:else}
	<div bind:this={cardsEl}>
		{#each rows as card (card.document_id)}
			{@const collapsed = !expandedCards.has(card.document_id)}
			{@const grayCount = card.flags.filter((flag) => flag.class === 'gray').length}
			{@const missingCount = card.flags.filter((flag) => flag.class === 'missing').length}
			{@const tagsOpen = expandedTags.has(card.document_id)}
			<article
				class="mb-3 rounded-lg border border-clay-800 bg-clay-900 p-4"
				data-doc-id={card.document_id}
			>
				<header class="flex items-start gap-2">
					<button
						type="button"
						class={cardToggle}
						aria-expanded={!collapsed}
						aria-controls={`coverage-body-${card.document_id}`}
						aria-label={`Toggle details for ${card.document_title}`}
						title={collapsed ? 'Expand the card' : 'Collapse the card'}
						onclick={() => toggleCard(card.document_id)}
					>
						<Icon name={collapsed ? 'chevron-right' : 'chevron-down'} size={14} />
					</button>
					<div class="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-3 gap-y-1">
						<a
							href={resolve(`documents/${card.document_uuid}`)}
							class="text-[0.9375rem] font-semibold text-parchment-200 underline decoration-parchment-500/30 underline-offset-2 hover:text-lapis-300"
							>{card.document_title ?? ''}</a
						>
						<span class="text-xs text-parchment-500 tabular-nums"
							>{card.flags.length} open{#if missingCount > 0}
								· {missingCount} missing{/if}{#if grayCount > 0}
								· {grayCount} gray{/if}</span
						>
						<span class="ms-auto text-xs whitespace-nowrap text-parchment-600"
							>flagged {formatDate(card.flagged_at)}</span
						>
					</div>
				</header>

				{#if !collapsed}
					<div id={`coverage-body-${card.document_id}`} class="mt-2.5 ps-8 max-sm:ps-0">
						<div
							class="flex items-start gap-2 rounded-md border border-clay-800/80 bg-clay-950/40 px-2.5 py-1.5"
						>
							<span class="{sectionLabel} shrink-0 leading-5">Current tags</span>
							{#if (card.current_tags ?? []).length > 0}
								<div class="flex min-w-0 flex-1 flex-col gap-1">
									<div
										class="flex flex-wrap items-center gap-1 {tagsOpen
											? ''
											: 'max-h-[1.35rem] overflow-hidden'}"
										data-current-tags
									>
										{#each card.current_tags as currentTag (currentTag)}
											<span class={pillCurrent}>{currentTag}</span>
										{/each}
									</div>
									<button
										type="button"
										class="self-start bg-transparent p-0 text-[0.6875rem] text-parchment-600 hover:text-parchment-300 hover:underline hover:underline-offset-[3px] focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
										aria-expanded={tagsOpen}
										hidden={!tagsOpen && !overflowById[card.document_id]}
										onclick={() => toggleTags(card.document_id)}
									>
										{tagsOpen ? 'show fewer' : '+ more'}
									</button>
								</div>
							{:else}
								<span class="text-xs leading-5 text-parchment-600 italic">No tags yet</span>
							{/if}
						</div>

						<section class="mt-3" aria-label="Proposed tags">
							<h3 class="mb-1.5 {sectionLabel}">Proposed</h3>
							<ul class="flex flex-col gap-1.5">
								{#each card.flags as flag (flag.id)}
									{@const registered =
										flag.class === 'missing' && registeredNames.has(flag.tag_name.toLowerCase())}
									{@const assigned = (card.current_tags ?? []).some(
										(tag) => tag.toLowerCase() === flag.tag_name.toLowerCase()
									)}
									<li
										class="flex flex-wrap items-center gap-x-2.5 gap-y-1.5 rounded-lg border border-clay-800 bg-clay-950/35 px-2.5 py-2"
									>
										<button
											type="button"
											class={flagName}
											title="Look up this term"
											onclick={() => openDefinition(flag.tag_name)}>{flag.tag_name}</button
										>
										<span class="inline-flex flex-wrap items-center gap-1.5">
											{#if flag.class === 'missing'}
												<span class={pillMissing} title={classTips.missing}>missing</span>
											{:else}
												<span class={pillGray} title={classTips.gray}>{flag.class}</span>
											{/if}
											<span class={pillSource} title={sourceTips[flag.source] ?? ''}
												>{flag.source}</span
											>
											{#if assigned && !registered}
												<span
													class={pillDup}
													title="The document already carries a tag with this name — applying it changes nothing"
													>already assigned</span
												>
											{/if}
										</span>
										{#if registered}
											<span class="ms-auto text-xs text-emerald-400"
												>✓ Value registered — awaiting the next audit pass</span
											>
										{:else if canModerate}
											<span class="ms-auto inline-flex flex-wrap items-center gap-1.5">
												{#if flag.class === 'missing'}
													<button
														type="button"
														class={btnCreate}
														title="Register this missing name provisionally in the vocabulary"
														disabled={acting !== null}
														onclick={() => createValue(flag)}>Create value</button
													>
												{:else}
													<button
														type="button"
														class={btnApply}
														title="Attach this tag to the document"
														disabled={acting !== null}
														onclick={() => applyOne(card, flag)}>Apply</button
													>
													<button
														type="button"
														class={btnDismiss}
														title="Record that this tag does not apply to the document"
														disabled={acting !== null}
														onclick={() => dismissOne(card, flag)}>Dismiss</button
													>
												{/if}
											</span>
										{/if}
									</li>
								{/each}
							</ul>
						</section>

						{#if canModerate && grayCount > 0}
							<footer
								class="mt-3 flex flex-wrap items-center gap-2 border-t border-clay-800 pt-2.5"
							>
								<button
									type="button"
									class={btnApply}
									title={`Apply all ${grayCount} gray flag${grayCount === 1 ? '' : 's'} on this document`}
									disabled={acting !== null}
									onclick={() => applyAll(card)}>Apply all gray ({grayCount})</button
								>
								<button
									type="button"
									class={btnDismiss}
									title={`Dismiss all ${grayCount} gray flag${grayCount === 1 ? '' : 's'} on this document`}
									disabled={acting !== null}
									onclick={() => dismissAll(card)}>Dismiss all gray ({grayCount})</button
								>
							</footer>
						{/if}
					</div>
				{/if}
			</article>
		{/each}
	</div>

	{#if totalDocs > 0}
		<div class="flex flex-wrap items-center justify-between gap-3 pt-1 text-sm">
			<p class="text-parchment-500">
				Showing {pager.rangeStart}–{pager.rangeEnd} of {formatNumber(totalDocs)}{#if pageCount > 1}
					<span class="text-parchment-600"> · page {query.page + 1} of {pageCount}</span>{/if}
			</p>
			<div class="flex items-center gap-3">
				<label class="flex items-center gap-2 text-parchment-400">
					Per page
					<select
						id="coverage-page-size"
						name="coverage-page-size"
						value={query.pageSize}
						onchange={(event) => cards.update({ pageSize: parseInt(event.target.value) })}
						class="rounded-md border border-clay-700 bg-clay-950 px-2 py-1 text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
					>
						{#each [25, 50, 100] as size (size)}
							<option value={size}>{size}</option>
						{/each}
					</select>
				</label>
				<button
					type="button"
					disabled={query.page === 0}
					onclick={() => cards.update({ page: query.page - 1 })}
					class={pagerButton}>Prev</button
				>
				<button
					type="button"
					disabled={!pager.hasMore}
					onclick={() => cards.update({ page: query.page + 1 })}
					class={pagerButton}>Next</button
				>
			</div>
		</div>
	{/if}
{/if}

<SlideOver open={helpOpen} title="Coverage review guide" onClose={() => (helpOpen = false)}>
	<div class="flex flex-col gap-4 text-[0.8125rem] leading-relaxed text-parchment-400">
		<section>
			<h3 class="mb-1 text-[0.8125rem] font-semibold text-parchment-200">Reading a card</h3>
			<p>
				Each card is one flagged document. The <b class="font-medium text-parchment-300"
					>Current tags</b
				>
				line shows the tags the document already carries; the
				<b class="font-medium text-parchment-300">Proposed</b> section lists the coverage audit's
				readings for it. Use the chevron to collapse a card to its summary line, and
				<b class="font-medium text-parchment-300">+ more</b> /
				<b class="font-medium text-parchment-300">show fewer</b> to expand a Current tags line that clips
				to one line.
			</p>
		</section>
		<section>
			<h3 class="mb-1 text-[0.8125rem] font-semibold text-parchment-200">Class</h3>
			<p class="mt-1">
				<span class={pillMissing}>missing</span> the audit judged the tag applies, but it is not in
				the vocabulary yet, so <b class="font-medium text-parchment-300">Create value</b> registers it
				provisionally.
			</p>
			<p class="mt-1">
				<span class={pillGray}>gray</span> the audit could not decide and left it for review, so
				<b class="font-medium text-parchment-300">Apply</b> attaches it or
				<b class="font-medium text-parchment-300">Dismiss</b> records that it does not apply.
			</p>
		</section>
		<section>
			<h3 class="mb-1 text-[0.8125rem] font-semibold text-parchment-200">Source</h3>
			<p class="mt-1">
				<span class={pillSource}>trigger</span> the semantic matcher’s strong band proposed the tag.
			</p>
			<p class="mt-1">
				<span class={pillSource}>lexical</span> a weaker matcher hit confirmed by a literal text match.
			</p>
		</section>
		<section>
			<h3 class="mb-1 text-[0.8125rem] font-semibold text-parchment-200">Actions</h3>
			<p>
				<b class="font-medium text-parchment-300">Apply all gray</b> and
				<b class="font-medium text-parchment-300">Dismiss all gray</b> act on every open gray flag in
				the card; missing names need Create value first. Dismissing records a not-applies outcome and
				the pair is not re-flagged while the document text is unchanged. Creating a value registers the
				name provisionally and the fill lands on a later audit pass.
			</p>
		</section>
		<section>
			<h3 class="mb-1 text-[0.8125rem] font-semibold text-parchment-200">Already assigned</h3>
			<p>
				<span class={pillDup}>already assigned</span> the proposed name matches a tag the document already
				carries; applying it changes nothing.
			</p>
		</section>
	</div>
</SlideOver>

<SlideOver open={defineOpen} title="Tag definition" onClose={() => (defineOpen = false)}>
	<TagDefinitionPanel term={defineTerm} />
</SlideOver>
