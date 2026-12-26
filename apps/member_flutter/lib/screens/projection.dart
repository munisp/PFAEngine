import 'dart:async';

import 'package:flutter/material.dart';

import '../api/client.dart';

/// ProjectionScreen: "Wetin my pension go be?" — interactive retirement
/// projection. Quick chips + a slider for the monthly contribution, chips
/// for the years, a result card and a lightweight bar chart drawn with
/// plain widgets (no chart dependency, small binary). The footnote states
/// the assumptions and that these are estimates, not a promise.
class ProjectionScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const ProjectionScreen(
      {super.key, required this.api, required this.memberId});

  @override
  State<ProjectionScreen> createState() => _ProjectionScreenState();
}

class _ProjectionScreenState extends State<ProjectionScreen> {
  static const contribPresets = [5000, 10000, 25000, 50000, 100000, 250000];
  static const yearPresets = [5, 10, 15, 20, 25, 30];

  double _monthly = 25000;
  int _years = 20;
  RetirementProjection? _result;
  bool _busy = false;
  String _error = '';
  Timer? _debounce;

  @override
  void initState() {
    super.initState();
    _schedule();
  }

  @override
  void dispose() {
    _debounce?.cancel();
    super.dispose();
  }

  void _schedule() {
    // Debounce so slider drags don't hammer the gateway on slow networks.
    _debounce?.cancel();
    _debounce = Timer(const Duration(milliseconds: 350), _run);
  }

  Future<void> _run() async {
    setState(() {
      _busy = true;
      _error = '';
    });
    try {
      final r = await widget.api.retirementProjection(
          widget.memberId, (_monthly.round() * 100), _years);
      if (!mounted) return;
      setState(() => _result = r);
    } catch (_) {
      if (!mounted) return;
      setState(() => _error = 'Could not load the projection. Try again.');
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('Wetin my pension go be?')),
      body: RefreshIndicator(
        onRefresh: _run,
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: const EdgeInsets.all(16),
          children: [
          Card(
            child: Padding(
              padding: const EdgeInsets.all(16),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text('Monthly contribution',
                      style: theme.textTheme.labelLarge),
                  Text('${formatNaira((_monthly.round() * 100))} every month',
                      style: theme.textTheme.titleMedium),
                  Wrap(
                    spacing: 8,
                    children: [
                      for (final p in contribPresets)
                        ChoiceChip(
                          label: Text('₦${p ~/ 1000}k'),
                          selected: _monthly.round() == p,
                          onSelected: (_) {
                            setState(() => _monthly = p.toDouble());
                            _schedule();
                          },
                        ),
                    ],
                  ),
                  Slider(
                    value: _monthly,
                    min: 5000,
                    max: 500000,
                    divisions: 495,
                    label: formatNaira(_monthly.round() * 100),
                    onChanged: (v) {
                      setState(() => _monthly = v);
                      _schedule();
                    },
                  ),
                  const SizedBox(height: 8),
                  Text('Years before you retire',
                      style: theme.textTheme.labelLarge),
                  Wrap(
                    spacing: 8,
                    children: [
                      for (final y in yearPresets)
                        ChoiceChip(
                          label: Text('$y'),
                          selected: _years == y,
                          onSelected: (_) {
                            setState(() => _years = y);
                            _schedule();
                          },
                        ),
                    ],
                  ),
                ],
              ),
            ),
          ),
          if (_busy) const LinearProgressIndicator(),
          if (_error.isNotEmpty)
            Padding(
              padding: const EdgeInsets.all(8),
              child: Text(_error,
                  style: TextStyle(color: theme.colorScheme.error)),
            ),
          if (_result != null && !_busy) ...[
            Card(
              child: Padding(
                padding: const EdgeInsets.all(20),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text('Wetin you fit collect every month',
                        style: theme.textTheme.labelLarge),
                    Text(formatNaira(_result!.sustainableMonthlyKobo),
                        style: theme.textTheme.headlineLarge),
                    Text(
                        'Your money fit last reach age ${_result!.depletionAge}'),
                    const SizedBox(height: 12),
                    _BalanceChart(years: _result!.years),
                    const SizedBox(height: 8),
                    Text(
                      'Assumptions: ${_result!.inflationBps / 100}% inflation, '
                      '${_result!.realReturnBps / 100}% real return · '
                      'Estimates only, no be promise.',
                      style: theme.textTheme.bodySmall,
                    ),
                  ],
                ),
              ),
            ),
          ],
          ],
        ),
      ),
    );
  }
}

/// _BalanceChart draws the year-by-year glide path as simple bars built
/// from widgets — no chart package, keeping the binary small. Every bar is
/// exposed to screen readers via its tooltip/semantics label.
class _BalanceChart extends StatelessWidget {
  final List<ProjectionYear> years;
  const _BalanceChart({required this.years});

  @override
  Widget build(BuildContext context) {
    final rows = years.where((y) => y.balanceKobo >= 0).toList();
    if (rows.isEmpty) return const SizedBox.shrink();
    final max = rows
        .map((y) => y.balanceKobo)
        .fold(1, (a, b) => a > b ? a : b);
    final color = Theme.of(context).colorScheme.primary;
    return Semantics(
      label: 'Year-by-year pension balance, age ${rows.first.age} to '
          '${rows.last.age}',
      child: SizedBox(
        height: 120,
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.end,
          children: [
            for (var i = 0; i < rows.length; i++)
              Expanded(
                child: Tooltip(
                  message:
                      'Age ${rows[i].age}: ${formatNaira(rows[i].balanceKobo)}',
                  child: Padding(
                    padding: const EdgeInsets.symmetric(horizontal: 1),
                    child: FractionallySizedBox(
                      heightFactor:
                          (rows[i].balanceKobo / max).clamp(0.02, 1.0),
                      child: Container(
                        decoration: BoxDecoration(
                          color: color.withValues(
                              alpha: 0.35 + 0.65 * (rows.length == 1
                                  ? 1
                                  : i / (rows.length - 1))),
                          borderRadius: BorderRadius.circular(2),
                        ),
                      ),
                    ),
                  ),
                ),
              ),
          ],
        ),
      ),
    );
  }
}
