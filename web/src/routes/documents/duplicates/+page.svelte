<script>
	import { resolve } from '$app/paths';
	import { SvelteSet } from 'svelte/reactivity';
	import { api } from '#lib/api.js';
	import Icon from '#lib/components/Icon.svelte';
	import SlideOver from '#lib/components/SlideOver.svelte';
	import {
		createListQuery,
		listWindow,
		parseView,
		serializeView
	} from '#lib/list/listQuery.svelte.js';
	import { QueryDraft } from '#lib/list/queryDraft.svelte.js';
	import { confirmStore } from '#lib/stores/confirmStore.svelte.js';
	import { toastStore } from '#lib/stores/toastStore.svelte.js';
	import * as authStore from '#lib/stores/authStore.svelte.js';
	import { formatDate, formatNumber, formatSize } from '#lib/utils/html.js';
	import { docIcon, typeLabel } from '#lib/utils/mime.js';

	const MIN_STEPS = [0.6, 0.7, 0.8, 0.9];
	const DEFAULT_THRESHOLD = 0.5;
	const IDLE_SCAN = { state: 'idle', batch_id: '', last_completed_at: null };
	const defaults = {
		q: '',
		min: 0,
		exact: false,
		page: 0,
		pageSize: 25,
		sortBy: '',
		sortOrder: 'desc'
	};

	const duplicatesQuery = {
		keys: ['q', 'min', 'exact', 'dup_page', 'dup_size', 'dup_sort', 'dup_order'],
		defaults,
		parse(searchParams) {
			const rawMin = Number.parseFloat(searchParams.get('min') ?? '');
			const min = MIN_STEPS.includes(rawMin) ? rawMin : 0;
			const view = parseView(searchParams, {
				prefix: 'dup',
				pageSizes: [25, 50, 100],
				defaultPageSize: defaults.pageSize,
				defaultSortBy: defaults.sortBy,
				defaultSortOrder: defaults.sortOrder
			});
			return {
				q: searchParams.get('q') ?? '',
				min,
				exact: searchParams.get('exact') === '1',
				...view
			};
		},
		serialize(state) {
			const entries = [];
			if (state.q !== '') entries.push(['q', state.q]);
			if (state.min > 0) entries.push(['min', String(state.min)]);
			if (state.exact) entries.push(['exact', '1']);
			entries.push(...serializeView(state, { prefix: 'dup', defaults }));
			return entries;
		}
	};

	async function fetchPairs({ limit, offset, query, signal }) {
		const data = await api.duplicates.list(
			{
				q: query.q,
				min_score: query.min > 0 ? query.min : undefined,
				exact_only: query.exact ? 1 : undefined,
				limit,
				offset
			},
			signal
		);
		if (!data) throw new Error('Failed to load duplicate pairs');
		return { items: data.results, total: data.total, scan: data.scan, threshold: data.threshold };
	}

	const pairs = createListQuery({
		fetcher: fetchPairs,
		codec: duplicatesQuery,
		sortKeys: [],
		keyField: 'id'
	});

	const draft = new QueryDraft(pairs);
	const failedThumbs = new SvelteSet();

	let busy = $state(null);
	let scanning = $state(false);
	let helpOpen = $state(false);

	const rows = $derived(pairs.rows);
	const query = $derived(pairs.query);
	const total = $derived(pairs.total ?? 0);
	const scan = $derived(pairs.data?.scan ?? IDLE_SCAN);
	const scanState = $derived(scan.state);
	const threshold = $derived(pairs.data?.threshold ?? DEFAULT_THRESHOLD);

	const minValue = $derived(query.min > 0 ? String(query.min) : '0');
	const minOptions = $derived.by(() => {
		const options = [{ value: '0', label: `Configured minimum (${Math.round(threshold * 100)}%)` }];
		for (const step of MIN_STEPS) {
			if (step > threshold + 1e-9) {
				options.push({ value: String(step), label: `${Math.round(step * 100)}%` });
			}
		}
		return options;
	});
	const isFiltered = $derived(query.q !== '' || query.min > 0 || query.exact);
	const filterSummary = $derived(
		isFiltered
			? `Showing ${formatNumber(rows.length)} of ${formatNumber(total)} pair${total === 1 ? '' : 's'}`
			: ''
	);
	const headerLabel = $derived.by(() => {
		if (!pairs.data) return '';
		if (isFiltered) return `${formatNumber(total)} matching pair${total === 1 ? '' : 's'}`;
		return `${formatNumber(total)} open pair${total === 1 ? '' : 's'}`;
	});
	const pageCount = $derived(total > 0 ? Math.ceil(total / query.pageSize) : 0);
	const pager = $derived(
		listWindow({ page: query.page, pageSize: query.pageSize, rowCount: rows.length, total })
	);

	const sections = $derived.by(() => {
		const groups = [];
		for (const pair of rows) {
			let group = groups.find((candidate) => candidate.id === pair.group_id);
			if (!group) {
				group = { id: pair.group_id, docs: pair.group_docs, pairs: pair.group_pairs, rows: [] };
				groups.push(group);
			}
			group.rows.push(pair);
		}
		return groups.sort((a, b) => a.id - b.id);
	});

	$effect(() => {
		if (scanState !== 'queued' && scanState !== 'running') return;
		const timer = setInterval(() => pairs.reload({ silent: true }), 10_000);
		return () => clearInterval(timer);
	});

	$effect(() => {
		if (!pairs.data || query.min <= 0 || query.min > threshold + 1e-9) return;
		pairs.update({ min: 0 });
	});

	const btnHelp =
		'inline-flex items-center gap-1.5 rounded-md border border-clay-700 px-2.5 py-1.5 text-xs font-medium text-parchment-300 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const btnScan =
		'rounded-lg bg-gold-500 px-4 py-2 text-sm font-medium text-clay-950 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:ring-offset-2 focus-visible:ring-offset-clay-950 disabled:opacity-50';
	const fieldLabel =
		'text-[0.59375rem] font-semibold tracking-[0.09em] uppercase text-parchment-600';
	const inputClass =
		'w-64 max-w-full rounded-md border border-clay-700 bg-clay-900 px-2.5 py-1.5 text-[0.8125rem] text-parchment-200 placeholder-parchment-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const selectClass =
		'rounded-md border border-clay-700 bg-clay-900 px-2.5 py-1.5 text-[0.8125rem] text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const chipIdle =
		'rounded-md border border-clay-700 px-2 py-1 text-xs text-parchment-400 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const chipActive =
		'rounded-md border border-gold-500 bg-gold-500 px-2 py-1 text-xs font-semibold text-clay-950 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const linkButton =
		'bg-transparent p-0 text-xs text-parchment-400 underline underline-offset-[3px] hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const badgeBase =
		'inline-flex items-center rounded-full border px-2 py-0.5 text-[0.6875rem] leading-[1.4] font-medium whitespace-nowrap';
	const badgeFile = `${badgeBase} border-lapis-300/40 bg-lapis-300/10 text-lapis-300`;
	const badgeText = `${badgeBase} border-gold-500/40 bg-gold-500/10 text-gold-300`;
	const signalChip =
		'inline-flex items-center rounded-full border border-clay-700 bg-clay-950/25 px-2 py-0.5 text-[0.6875rem] leading-[1.4] text-parchment-400';
	const signalChipMuted = `${signalChip} border-dashed text-parchment-600`;
	const btnKeep =
		'rounded-md border border-clay-700 bg-gold-500/10 px-2.5 py-1 text-xs font-medium text-gold-300 hover:border-gold-500 hover:bg-gold-500/20 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:cursor-default disabled:opacity-50';
	const btnDismiss =
		'rounded-md border border-gold-500/40 bg-gold-500/5 px-2.5 py-1 text-xs font-medium text-parchment-200 hover:border-gold-500 hover:bg-gold-500/15 hover:text-gold-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:cursor-default disabled:opacity-50';
	const pagerButton =
		'rounded-md border border-clay-700 px-2.5 py-1 text-parchment-400 hover:border-gold-500 hover:text-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const sectionHeading = 'text-[0.8125rem] font-semibold text-parchment-200';
	const strong = 'font-medium text-parchment-300';

	function pct(value) {
		return `${Math.round(value * 100)}%`;
	}

	function verdictPercent(pair) {
		if (pair.same_text_hash || pair.same_md5 || pair.same_sha512) return 100;
		return Math.min(99, Math.round(pair.jaccard * 100));
	}

	function verdictTitle(pair) {
		const raw = `${(pair.jaccard * 100).toFixed(1)}%`;
		if (pair.same_text_hash || pair.same_md5 || pair.same_sha512) {
			return `Identical content — raw similarity ${raw}`;
		}
		if (pair.jaccard * 100 >= 99.5) {
			return `Raw similarity ${raw} — shown as 99% because the pair is not an exact match`;
		}
		return `Raw similarity ${raw} — share of matching five-word sequences (Jaccard)`;
	}

	function docMeta(doc) {
		return [
			typeLabel(doc.original_type),
			doc.page_count > 0 ? `${doc.page_count}\u00A0pp` : null,
			doc.file_size > 0 ? formatSize(doc.file_size) : null
		]
			.filter(Boolean)
			.join(' · ');
	}

	function pairDocs(pair) {
		return [
			{
				side: 'a',
				doc: {
					uuid: pair.doc_a_uuid,
					title: pair.doc_a_title || 'Untitled',
					original_type: pair.doc_a_original_type,
					file_size: pair.doc_a_file_size,
					page_count: pair.doc_a_page_count,
					created_at: pair.doc_a_created_at,
					has_thumbnail: pair.doc_a_has_thumbnail
				}
			},
			{
				side: 'b',
				doc: {
					uuid: pair.doc_b_uuid,
					title: pair.doc_b_title || 'Untitled',
					original_type: pair.doc_b_original_type,
					file_size: pair.doc_b_file_size,
					page_count: pair.doc_b_page_count,
					created_at: pair.doc_b_created_at,
					has_thumbnail: pair.doc_b_has_thumbnail
				}
			}
		];
	}

	function clearFilters() {
		pairs.update({ q: '', min: 0, exact: false });
	}

	function handleDecisionFailure(result) {
		if (result?.status === 404) {
			toastStore.error('This pair is no longer open — refreshing');
			pairs.reload({ silent: true });
		} else if (result?.status === 409) {
			toastStore.error('This pair was already decided — refreshing');
			pairs.reload({ silent: true });
		} else if (result?.data?.error) {
			toastStore.error(result.data.error);
		} else {
			toastStore.error(`Decision failed (${result?.status ?? 0})`);
		}
	}

	async function keepPair(pair, side) {
		if (busy !== null && busy.startsWith(`${pair.id}:`)) return;
		const keptTitle = (side === 'a' ? pair.doc_a_title : pair.doc_b_title) || 'Untitled';
		const trashedTitle = (side === 'a' ? pair.doc_b_title : pair.doc_a_title) || 'Untitled';
		const ok = await confirmStore.confirm({
			title: `Keep “${keptTitle}”?`,
			message: `“${keptTitle}” stays in the library. “${trashedTitle}” moves to Trash and can be restored from the Trash page.`,
			danger: true
		});
		if (!ok) return;
		busy = `${pair.id}:keep_${side}`;
		const result = await api.duplicates.decide(
			pair.doc_a_id,
			pair.doc_b_id,
			side === 'a' ? 'keep_a' : 'keep_b'
		);
		busy = null;
		if (result?.ok) {
			toastStore.success(`Kept “${keptTitle}” — “${trashedTitle}” moved to Trash`);
			pairs.reload({ silent: true });
			return;
		}
		handleDecisionFailure(result);
	}

	async function dismissPair(pair) {
		if (busy !== null && busy.startsWith(`${pair.id}:`)) return;
		busy = `${pair.id}:dismiss`;
		const result = await api.duplicates.decide(pair.doc_a_id, pair.doc_b_id, 'not_duplicate');
		busy = null;
		if (result?.ok) {
			toastStore.success(
				'Pair dismissed — both documents kept. It stays hidden while their text is unchanged.'
			);
			pairs.reload({ silent: true });
			return;
		}
		handleDecisionFailure(result);
	}

	async function runScan() {
		const ok = await confirmStore.confirm({
			title: 'Run duplicate scan?',
			message:
				'Queue a full-corpus duplicate scan now? A sweep compares every live enriched document’s extracted text; it runs in the background and results appear in this list when it finishes.'
		});
		if (!ok) return;
		scanning = true;
		const result = await api.duplicates.scan();
		scanning = false;
		if (result?.ok || result?.status === 202) {
			toastStore.success('Duplicate scan queued — results appear when the sweep finishes');
			pairs.reload({ silent: true });
		} else if (result?.status === 409) {
			toastStore.error('A duplicate scan is already queued');
			pairs.reload({ silent: true });
		} else {
			toastStore.error('Failed to queue the duplicate scan');
		}
	}
</script>

{#if !authStore.authResolved()}
	<p class="text-parchment-500">Loading…</p>
{:else if authStore.authEnabled() && !authStore.isEditor()}
	<p class="text-parchment-500">You do not have permission to view this page.</p>
{:else}
	<div class="space-y-4">
		<div>
			<div class="flex flex-wrap items-center gap-2.5">
				<h1 class="text-2xl font-semibold text-parchment-200">Possible Duplicates</h1>
				{#if headerLabel}
					<span
						class="inline-flex items-center rounded-full bg-clay-800 px-2.5 py-0.5 text-[0.6875rem] font-medium text-parchment-300 tabular-nums"
						>{headerLabel}</span
					>
				{/if}
			</div>
			<p class="mt-1 max-w-3xl text-[0.8125rem] text-parchment-500">
				Content-similar document pairs awaiting review. Nothing is removed from your library until
				you choose which copy to keep.
			</p>
		</div>

		<section
			class="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-clay-800 bg-clay-900 px-3.5 py-2.5"
			aria-label="Duplicate scan status"
		>
			<div class="flex items-start gap-2.5 text-[0.8125rem] text-parchment-400">
				<span
					class="mt-1.5 h-1.5 w-1.5 shrink-0 rounded-full {scanState === 'idle'
						? 'bg-emerald-400'
						: 'animate-pulse bg-gold-400 motion-reduce:animate-none'}"
					aria-hidden="true"
				></span>
				<div>
					{#if scan.last_completed_at}
						<span
							><b class="font-semibold text-parchment-300">Last scan</b> · {formatDate(
								scan.last_completed_at
							)}</span
						>
					{:else}
						<span>No completed scan yet</span>
					{/if}
					{#if pairs.data}
						<span class="mt-0.5 block text-xs text-parchment-600"
							>Review threshold {Math.round(threshold * 100)}% · fuzzy pairs below it are not
							recorded</span
						>
					{/if}
				</div>
			</div>
			<div class="flex items-center gap-1.5">
				<button
					type="button"
					class={btnHelp}
					title="Open the duplicate review guide"
					onclick={() => (helpOpen = true)}
				>
					<Icon name="help" size={14} />
					Help
				</button>
				<button
					type="button"
					class={btnScan}
					disabled={scanning || scanState !== 'idle'}
					onclick={runScan}
				>
					{scanning ? 'Queueing…' : scanState !== 'idle' ? 'Scan Queued' : 'Run Scan'}
				</button>
			</div>
		</section>

		{#if scanState !== 'idle'}
			<div
				class="flex flex-wrap items-center gap-2 rounded-lg border border-gold-500/35 bg-gold-500/10 px-3.5 py-2.5 text-[0.8125rem] text-gold-300"
				role="status"
			>
				<span
					class="h-3.5 w-3.5 shrink-0 animate-spin rounded-full border-2 border-gold-500/30 border-t-gold-400 motion-reduce:animate-none"
					aria-hidden="true"
				></span>
				<span class="min-w-[12rem] flex-1">
					{scanState === 'running' ? 'Duplicate scan running' : 'Duplicate scan queued'} — results appear
					when the sweep finishes.
				</span>
				{#if scan.batch_id}
					<a
						href={resolve(`tasks?batch=${scan.batch_id}`)}
						class="underline underline-offset-[3px] hover:text-gold-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
						>View Task ↗</a
					>
				{/if}
			</div>
		{/if}

		<div class="flex flex-wrap items-end gap-x-3 gap-y-2.5">
			<label class="flex flex-col gap-1 {fieldLabel}">
				Title
				<input
					type="search"
					name="q"
					autocomplete="off"
					placeholder="Filter by title…"
					bind:value={draft.value}
					oninput={draft.markEdited}
					onfocus={draft.focus}
					onblur={draft.blur}
					class="{inputClass} font-normal tracking-normal normal-case"
				/>
			</label>
			<label class="flex flex-col gap-1 {fieldLabel}">
				Content similarity at least
				<select
					value={minValue}
					onchange={(event) => pairs.update({ min: Number.parseFloat(event.target.value) || 0 })}
					class="{selectClass} font-normal tracking-normal normal-case"
				>
					{#each minOptions as option (option.value)}
						<option value={option.value}>{option.label}</option>
					{/each}
				</select>
			</label>
			<div class="flex flex-col gap-1">
				<span class={fieldLabel}>Filter</span>
				<button
					type="button"
					class={query.exact ? chipActive : chipIdle}
					aria-pressed={query.exact}
					onclick={() => pairs.update({ exact: !query.exact })}
				>
					Exact Matches Only
				</button>
			</div>
			{#if isFiltered}
				<button type="button" class="mb-1.5 {linkButton}" onclick={clearFilters}>
					Clear Filters
				</button>
			{/if}
			{#if filterSummary}
				<span class="ms-auto self-end pb-1 text-xs text-parchment-500 tabular-nums"
					>{filterSummary}</span
				>
			{/if}
		</div>

		{#if pairs.loading && rows.length === 0}
			<p class="text-[0.8125rem] text-parchment-500">Loading duplicate pairs…</p>
		{:else if pairs.error}
			<div
				class="rounded-lg border border-dashed border-clay-800 px-4 py-12 text-center text-[0.8125rem] text-parchment-500"
				role="status"
			>
				<p>{pairs.error}</p>
				<button
					type="button"
					class="mt-3 rounded-md border border-clay-700 px-2.5 py-1 text-parchment-300 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
					onclick={() => pairs.reload()}
				>
					Retry
				</button>
			</div>
		{:else if rows.length === 0}
			<div
				class="rounded-lg border border-dashed border-clay-800 px-4 py-12 text-center text-[0.8125rem] text-parchment-500"
			>
				{#if isFiltered}
					<p>
						No pairs match these filters.
						<button type="button" class={linkButton} onclick={clearFilters}>Clear Filters</button>
					</p>
				{:else}
					<p class="font-semibold text-parchment-300">No open duplicate pairs</p>
					<p class="mt-1">
						Run a scan to compare enriched documents. Decisions stay hidden until a document’s text
						changes.
					</p>
				{/if}
			</div>
		{:else}
			<div class="flex flex-col gap-4">
				{#each sections as group (group.id)}
					<section
						class="flex flex-col gap-2"
						aria-label={group.pairs > 1 ? 'Related copies' : 'Possible duplicate pair'}
					>
						{#if group.pairs > 1}
							<header class="flex flex-wrap items-baseline gap-2 px-0.5">
								<span
									class="text-[0.59375rem] font-semibold tracking-[0.09em] text-parchment-600 uppercase"
									>Related copies</span
								>
								<span class="text-xs text-parchment-500 tabular-nums"
									>{formatNumber(group.docs)} document{group.docs === 1 ? '' : 's'} · {formatNumber(
										group.pairs
									)} pair{group.pairs === 1 ? '' : 's'}{#if group.rows.length < group.pairs}
										· {group.rows.length} shown{/if}</span
								>
							</header>
						{/if}

						{#each group.rows as pair (pair.id)}
							{@const exactFile = pair.same_md5 || pair.same_sha512}
							{@const exactText = pair.same_text_hash}
							{@const isExact = exactFile || exactText}
							{@const isPairBusy = busy !== null && busy.startsWith(`${pair.id}:`)}
							<article
								class="overflow-hidden rounded-lg border [contain-intrinsic-size:auto_14rem] [content-visibility:auto] {isExact
									? 'border-gold-500/40'
									: 'border-clay-800'} bg-clay-900"
							>
								<header
									class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-b border-clay-800 bg-clay-950/35 px-4 py-2.5"
								>
									<div
										class="flex flex-wrap items-baseline gap-x-2 gap-y-1"
										title={verdictTitle(pair)}
									>
										<span
											class="text-xl leading-tight font-semibold tabular-nums {isExact
												? 'text-gold-300'
												: 'text-parchment-200'}">{verdictPercent(pair)}%</span
										>
										<span class="text-[0.8125rem] text-parchment-400">similar text</span>
										{#if exactFile}
											<span class={badgeFile}>Identical file</span>
										{/if}
										{#if exactText}
											<span class={badgeText}>Identical text</span>
										{/if}
									</div>
									<div class="flex flex-wrap items-center gap-1.5">
										{#if !isExact}
											<span
												class={signalChip}
												title="Share of the shorter document’s text found in the longer one; 100% means one text is fully contained in the other"
												>{pct(pair.containment)} of the shorter text appears in the other</span
											>
										{/if}
										<span class={signalChip} title="Overlap of title words (Jaccard)"
											>Title match {pct(pair.title_jaccard)}</span
										>
										{#if pair.author_jaccard == null}
											<span
												class={signalChipMuted}
												title="At least one document has no author data; this is not a low match"
												>Author match: no author data</span
											>
										{:else}
											<span class={signalChip} title="Shared author set (Jaccard)"
												>Author match {pct(pair.author_jaccard)}</span
											>
										{/if}
									</div>
								</header>

								<div class="grid md:grid-cols-2">
									{#each pairDocs(pair) as item (item.side)}
										{@const doc = item.doc}
										{@const icon = docIcon(doc.original_type)}
										<section
											class="flex min-w-0 gap-2.5 p-4 {item.side === 'b'
												? 'border-t border-clay-800 md:border-t-0 md:border-l'
												: ''}"
											aria-label={doc.title}
										>
											<div
												class="flex h-[4.25rem] w-[3.25rem] shrink-0 items-center justify-center overflow-hidden rounded border border-clay-700 bg-clay-800"
											>
												{#if doc.has_thumbnail && !failedThumbs.has(doc.uuid)}
													<img
														src={`/api/v1/documents/${doc.uuid}/thumbnail`}
														alt=""
														loading="lazy"
														width="65"
														height="85"
														onerror={() => failedThumbs.add(doc.uuid)}
														class="h-full w-full object-cover"
													/>
												{:else}
													<Icon
														name={icon.name}
														size={22}
														strokeWidth={1.5}
														class={icon.colorClass}
													/>
												{/if}
											</div>
											<div class="flex min-w-0 flex-1 flex-col gap-0.5">
												<a
													href={resolve(`documents/${doc.uuid}`)}
													title="Open document detail"
													class="self-start text-[0.9375rem] leading-snug font-semibold wrap-break-word text-parchment-200 underline decoration-parchment-500/30 underline-offset-2 hover:text-lapis-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
													>{doc.title}</a
												>
												<p class="text-xs text-parchment-500 tabular-nums">{docMeta(doc)}</p>
												{#if doc.created_at}
													<p class="text-xs text-parchment-600 tabular-nums">
														Added {formatDate(doc.created_at)}
													</p>
												{/if}
												<div class="mt-2 flex flex-wrap items-center gap-2">
													<button
														type="button"
														class={btnKeep}
														disabled={isPairBusy}
														title="Keep this document and move the other copy to Trash"
														onclick={() => keepPair(pair, item.side)}
														>{busy === `${pair.id}:keep_${item.side}`
															? 'Moving other to Trash…'
															: 'Keep This Copy'}</button
													>
													<a
														href={resolve(`documents/${doc.uuid}`)}
														target="_blank"
														rel="noopener"
														class="border-b border-dotted border-parchment-500/40 text-[0.6875rem] text-parchment-500 hover:text-parchment-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
														>Open ↗</a
													>
												</div>
											</div>
										</section>
									{/each}
								</div>

								<footer
									class="flex flex-wrap items-center justify-between gap-2 border-t border-clay-800 bg-clay-950/20 px-4 py-2.5"
								>
									<span class="text-[0.6875rem] text-parchment-600"
										>Dismissing keeps both documents and hides this pair while their text is
										unchanged.</span
									>
									<button
										type="button"
										class={btnDismiss}
										disabled={isPairBusy}
										title="Keep both documents and hide this pair until either text changes"
										onclick={() => dismissPair(pair)}>Not a Duplicate</button
									>
								</footer>
							</article>
						{/each}
					</section>
				{/each}

				{#if total > 0}
					<div class="flex flex-wrap items-center justify-between gap-3 pt-1 text-sm">
						<p class="text-parchment-500">
							Showing {formatNumber(pager.rangeStart)}–{formatNumber(pager.rangeEnd)} of {formatNumber(
								total
							)}{#if pageCount > 1}
								<span class="text-parchment-600"> · page {query.page + 1} of {pageCount}</span>{/if}
						</p>
						<div class="flex items-center gap-3">
							<label class="flex items-center gap-2 text-parchment-400">
								Per page
								<select
									value={query.pageSize}
									onchange={(event) => pairs.update({ pageSize: parseInt(event.target.value, 10) })}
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
								onclick={() => pairs.update({ page: query.page - 1 })}
								class={pagerButton}>Prev</button
							>
							<button
								type="button"
								disabled={!pager.hasMore}
								onclick={() => pairs.update({ page: query.page + 1 })}
								class={pagerButton}>Next</button
							>
						</div>
					</div>
				{/if}
			</div>
		{/if}

		<SlideOver open={helpOpen} title="Duplicate Review Help" onClose={() => (helpOpen = false)}>
			<div class="flex flex-col gap-4 text-[0.8125rem] leading-relaxed text-parchment-400">
				<section>
					<h3 class="mb-1 {sectionHeading}">Reading a Pair</h3>
					<p>
						Each card shows two documents flagged as possible copies. The large percentage is the
						<b class={strong}>content similarity</b>: the share of matching five-word sequences
						between the two extracted texts. It is a probability signal, not proof.
					</p>
					<p class="mt-1">
						<span class={badgeFile}>Identical file</span> means both documents have the same file
						checksum (MD5 or SHA-512). <span class={badgeText}>Identical text</span> means their extracted
						text hashes match even when the files differ (for example, a re-scan or re-export).
					</p>
					<p class="mt-1">
						Supporting chips explain why a fuzzy pair was flagged:
						<b class={strong}>“92% of the shorter text appears in the other”</b> is containment —
						100% means the shorter document is entirely contained in the longer one;
						<b class={strong}>title match</b> compares title words;
						<b class={strong}>author match</b>
						compares the shared author set and reads “no author data” when at least one document has no
						author data. That is not a low match.
					</p>
				</section>
				<section>
					<h3 class="mb-1 {sectionHeading}">Related Copies</h3>
					<p>
						When several open pairs share documents, they appear together under a
						<b class={strong}>Related copies</b> heading that names the document and pair counts across
						the whole open queue. Keeping one copy and trashing another removes every open pair that involved
						the trashed document.
					</p>
				</section>
				<section>
					<h3 class="mb-1 {sectionHeading}">Actions</h3>
					<p>
						<b class={strong}>Keep this copy</b> leaves that document in the library and moves the other
						copy to Trash. The confirmation names both documents; a trashed copy can be restored from
						the Trash page within the configured retention period.
					</p>
					<p class="mt-1">
						<b class={strong}>Not a duplicate</b> keeps both documents and hides the pair. The pair stays
						hidden until either document’s extracted text changes.
					</p>
				</section>
				<section>
					<h3 class="mb-1 {sectionHeading}">Scanning</h3>
					<p>
						A scheduled sweep compares every live enriched document’s text.
						<b class={strong}>Run scan</b> queues a full-corpus pass in the background; the status strip
						links to its task. Exact duplicates are always reported; the review threshold in Settings
						→ Duplicates only gates fuzzy matches.
					</p>
				</section>
			</div>
		</SlideOver>
	</div>
{/if}
