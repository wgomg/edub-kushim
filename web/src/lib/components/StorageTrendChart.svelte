<script>
	import { formatSize } from '#lib/utils/html.js';

	let { points = [], mode = 'cumulative' } = $props();

	const W = 760;
	const H = 220;
	const PAD = { l: 64, r: 16, t: 14, b: 30 };

	const shortDateFormatter = new Intl.DateTimeFormat(undefined, {
		month: 'short',
		day: 'numeric',
		timeZone: 'UTC'
	});

	let hoverIndex = $state(null);
	let tip = $state({ left: 0, top: 0 });
	let wrapEl = $state(null);
	let svgEl = $state(null);

	function niceScale(max) {
		if (!max || max <= 0) {
			return { max: 1, ticks: [0, 0.25, 0.5, 0.75, 1] };
		}
		const magnitude = 10 ** Math.floor(Math.log10(max));
		const normalized = max / magnitude;
		let stepBase;
		if (normalized <= 1) stepBase = 1;
		else if (normalized <= 2) stepBase = 2;
		else if (normalized <= 2.5) stepBase = 2.5;
		else if (normalized <= 5) stepBase = 5;
		else stepBase = 10;
		const step = stepBase * magnitude;
		const top = Math.ceil(max / step) * step;
		const ticks = [];
		for (let i = 0; i <= 4; i++) ticks.push((top / 4) * i);
		return { max: top, ticks };
	}

	let chart = $derived.by(() => {
		const n = points.length;
		const values = points.map((p) => (mode === 'cumulative' ? p.cumulative_bytes : p.daily_bytes));
		const maxVal = Math.max(...values, 0);
		const scale = niceScale(maxVal);
		const plotW = W - PAD.l - PAD.r;
		const plotH = H - PAD.t - PAD.b;
		const slot = n > 0 ? plotW / n : plotW;
		const yFor = (v) => PAD.t + plotH - (v / scale.max) * plotH;
		const xLine = (i) => PAD.l + (n <= 1 ? plotW / 2 : (i / (n - 1)) * plotW);
		const xBar = (i) => PAD.l + i * slot + slot / 2;
		const yTicks = scale.ticks.map((tick) => ({ y: yFor(tick), label: formatSize(tick) }));
		const labels = [];
		if (n > 0) {
			const labelCount = Math.min(5, n);
			const indices = [];
			for (let k = 0; k < labelCount; k++) {
				const idx = Math.round((k / Math.max(1, labelCount - 1)) * (n - 1));
				if (!indices.includes(idx)) indices.push(idx);
			}
			for (const i of indices.sort((a, b) => a - b)) {
				const x = mode === 'daily' ? xBar(i) : xLine(i);
				labels.push({
					x,
					anchor: x < PAD.l + 20 ? 'start' : x > PAD.l + plotW - 20 ? 'end' : 'middle',
					label: shortDateFormatter.format(points[i].date)
				});
			}
		}
		const linePath = points
			.map(
				(p, i) =>
					`${i === 0 ? 'M' : 'L'} ${xLine(i).toFixed(1)} ${yFor(p.cumulative_bytes).toFixed(1)}`
			)
			.join(' ');
		const bottom = PAD.t + plotH;
		const areaPath =
			n > 0
				? `${linePath} L ${xLine(n - 1).toFixed(1)} ${bottom} L ${xLine(0).toFixed(1)} ${bottom} Z`
				: '';
		const barW = Math.max(1.5, slot * 0.72);
		const bars = points.map((p, i) => {
			const y = yFor(p.daily_bytes);
			return {
				x: xBar(i) - barW / 2,
				y,
				w: barW,
				h: Math.max(0, bottom - y)
			};
		});
		return {
			n,
			values,
			maxVal,
			plotW,
			plotH,
			slot,
			barW,
			yFor,
			xLine,
			xBar,
			yTicks,
			labels,
			linePath,
			areaPath,
			bars
		};
	});

	let firstPoint = $derived(points[0]);
	let lastPoint = $derived(points[points.length - 1]);
	let chartAria = $derived(
		`Storage ${mode === 'cumulative' ? 'cumulative' : 'daily increase'} chart, ${
			firstPoint && lastPoint
				? `${shortDateFormatter.format(firstPoint.date)} – ${shortDateFormatter.format(lastPoint.date)}`
				: 'no data'
		}, peak ${formatSize(chart.maxVal)}`
	);
	let hovered = $derived(hoverIndex != null ? points[hoverIndex] : null);
	let reversedPoints = $derived([...points].reverse());

	$effect(() => {
		points;
		mode;
		hoverIndex = null;
	});

	function handleMove(event) {
		if (!svgEl || !wrapEl || chart.n === 0) return;
		const rect = svgEl.getBoundingClientRect();
		const vx = ((event.clientX - rect.left) / rect.width) * W;
		let index;
		if (mode === 'cumulative') {
			index = chart.n <= 1 ? 0 : Math.round(((vx - PAD.l) / chart.plotW) * (chart.n - 1));
		} else {
			index = Math.floor((vx - PAD.l) / chart.slot);
		}
		index = Math.max(0, Math.min(chart.n - 1, index));
		hoverIndex = index;
		const wrapRect = wrapEl.getBoundingClientRect();
		let left = event.clientX - wrapRect.left + 12;
		let top = event.clientY - wrapRect.top - 12;
		if (left + 180 > wrapRect.width - 4) left = event.clientX - wrapRect.left - 180 - 12;
		if (top < 4) top = 4;
		if (top + 60 > wrapRect.height - 4) top = wrapRect.height - 64;
		tip = { left: Math.max(4, left), top: Math.max(4, top) };
	}
</script>

<div
	bind:this={wrapEl}
	class="relative mt-1.5 rounded-md border border-clay-800 bg-clay-950/35 p-1"
>
	<svg
		bind:this={svgEl}
		viewBox="0 0 {W} {H}"
		role="img"
		aria-label={chartAria}
		class="block h-auto w-full overflow-visible"
		onpointermove={handleMove}
		onpointerleave={() => (hoverIndex = null)}
	>
		<defs>
			<linearGradient id="storageAreaGrad" x1="0" x2="0" y1="0" y2="1">
				<stop offset="0%" stop-color="var(--color-gold-500)" stop-opacity="0.3" />
				<stop offset="100%" stop-color="var(--color-gold-500)" stop-opacity="0.02" />
			</linearGradient>
		</defs>
		{#each chart.yTicks as tick (tick.y)}
			<line
				x1={PAD.l}
				y1={tick.y}
				x2={PAD.l + chart.plotW}
				y2={tick.y}
				stroke="var(--color-clay-800)"
				stroke-width="1"
			/>
			<text
				x={PAD.l - 8}
				y={tick.y + 3.5}
				text-anchor="end"
				fill="var(--color-parchment-500)"
				font-size="10">{tick.label}</text
			>
		{/each}
		{#each chart.labels as label (label.x)}
			<text
				x={label.x}
				y={H - 8}
				text-anchor={label.anchor}
				fill="var(--color-parchment-500)"
				font-size="10">{label.label}</text
			>
		{/each}

		{#if mode === 'cumulative'}
			<path d={chart.areaPath} fill="url(#storageAreaGrad)" />
			<path
				d={chart.linePath}
				fill="none"
				stroke="var(--color-gold-500)"
				stroke-width="2"
				vector-effect="non-scaling-stroke"
			/>
			{#if chart.n === 1}
				<circle
					cx={chart.xLine(0)}
					cy={chart.yFor(chart.values[0])}
					r="3.5"
					fill="var(--color-gold-400)"
				/>
			{/if}
		{:else}
			{#each chart.bars as bar, i (i)}
				<rect
					x={bar.x}
					y={bar.y}
					width={bar.w}
					height={bar.h}
					rx={bar.w > 4 ? 1.5 : 0}
					fill="var(--color-lapis-400)"
				/>
			{/each}
		{/if}

		{#if hoverIndex != null && hovered}
			{@const hx = mode === 'cumulative' ? chart.xLine(hoverIndex) : chart.xBar(hoverIndex)}
			<line
				x1={hx}
				y1={PAD.t}
				x2={hx}
				y2={PAD.t + chart.plotH}
				stroke="var(--color-parchment-500)"
				stroke-width="1"
				stroke-dasharray="3 3"
			/>
			{#if mode === 'daily'}
				<rect
					x={hx - chart.barW / 2}
					y={PAD.t}
					width={chart.barW}
					height={chart.plotH}
					fill="var(--color-parchment-200)"
					fill-opacity="0.14"
				/>
			{:else}
				<circle
					cx={hx}
					cy={chart.yFor(hovered.cumulative_bytes)}
					r="4"
					fill="var(--color-gold-400)"
					stroke="var(--color-clay-950)"
					stroke-width="2"
				/>
			{/if}
		{/if}

		<rect x={PAD.l} y={PAD.t} width={chart.plotW} height={chart.plotH} fill="transparent" />
	</svg>

	{#if hoverIndex != null && hovered}
		<div
			class="pointer-events-none absolute z-10 rounded border border-clay-700 bg-clay-950 px-2 py-1.5 text-[0.6875rem] leading-snug whitespace-nowrap text-parchment-300 shadow-lg"
			style="left: {tip.left}px; top: {tip.top}px"
		>
			<strong class="block font-semibold text-parchment-100"
				>{shortDateFormatter.format(hovered.date)}</strong
			>
			{formatSize(hovered.daily_bytes)} added · {hovered.daily_count} docs<br />
			{formatSize(hovered.cumulative_bytes)} cumulative
		</div>
	{/if}
</div>

<details class="mt-2 text-xs text-parchment-500">
	<summary class="cursor-pointer text-parchment-400 hover:text-parchment-200">
		Show data table
	</summary>
	<div class="mt-1.5 max-h-52 overflow-auto rounded border border-clay-800">
		<table class="w-full text-[0.6875rem]">
			<thead class="sticky top-0 bg-clay-900">
				<tr class="border-b border-clay-800 text-left text-parchment-500">
					<th class="px-2 py-1.5 font-medium" scope="col">Date</th>
					<th class="px-2 py-1.5 font-medium" scope="col">Added</th>
					<th class="px-2 py-1.5 font-medium" scope="col">Cumulative</th>
				</tr>
			</thead>
			<tbody>
				{#each reversedPoints as p (p.key)}
					<tr class="border-b border-clay-800/40 last:border-b-0">
						<td class="px-2 py-1.5 tabular-nums">{p.key}</td>
						<td class="px-2 py-1.5 tabular-nums"
							>{formatSize(p.daily_bytes)} · {p.daily_count} docs</td
						>
						<td class="px-2 py-1.5 tabular-nums">{formatSize(p.cumulative_bytes)}</td>
					</tr>
				{/each}
			</tbody>
		</table>
	</div>
</details>
