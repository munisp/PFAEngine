import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';

/// Grow screen: retirement projection + auto-escalation + round-ups.
class GrowScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const GrowScreen({super.key, required this.api, required this.memberId});

  @override
  State<GrowScreen> createState() => _GrowScreenState();
}

class _GrowScreenState extends State<GrowScreen> {
  final balance = TextEditingController();
  final monthly = TextEditingController();
  final years = TextEditingController(text: '20');
  final salary = TextEditingController();
  Map<String, dynamic>? projection;
  Map<String, dynamic>? rule;
  Map<String, dynamic>? wallet;
  String error = '';
  bool busy = false;

  @override
  void initState() {
    super.initState();
    _refresh();
  }

  Future<void> _refresh() async {
    try {
      final r = await widget.api.escalationRules(widget.memberId);
      final rules = (r['rules'] as List?) ?? [];
      if (mounted && rules.isNotEmpty) {
        setState(() => rule = rules.first as Map<String, dynamic>);
      }
    } catch (_) {/* escalation card keeps its invite copy offline */}
    try {
      final r = await widget.api.roundupWallet(widget.memberId);
      if (mounted) setState(() => wallet = r['wallet'] as Map<String, dynamic>?);
    } catch (_) {/* round-ups card keeps its invite copy offline */}
  }

  Future<void> _project() async {
    setState(() {
      busy = true;
      error = '';
    });
    try {
      final r = await widget.api.advisoryProject({
        'balance_kobo': (double.parse(balance.text) * 100).round(),
        'monthly_contrib_kobo': (double.parse(monthly.text) * 100).round(),
        'years_to_retire': int.parse(years.text),
        'annual_return_bps': 800,
        'salary_kobo': (double.parse(salary.text) * 100).round(),
        'replacement_bps': 5000,
      });
      Haptics.success();
      setState(() => projection = r);
    } catch (e) {
      setState(() => error = e is OfflineException
          ? 'You are offline — projection needs a connection.'
          : '$e');
    }
    if (mounted) setState(() => busy = false);
  }

  Future<void> _turnOnEscalation() async {
    setState(() {
      busy = true;
      error = '';
    });
    try {
      final r =
          await widget.api.escalationEnrol(widget.memberId, 1800, 100, 2500);
      Haptics.success();
      setState(() => rule = r);
    } catch (e) {
      setState(() => error = '$e');
    }
    if (mounted) setState(() => busy = false);
  }

  Future<void> _turnOnRoundups() async {
    setState(() {
      busy = true;
      error = '';
    });
    try {
      final r = await widget.api.roundupOpen(widget.memberId, 10000, 500000);
      Haptics.success();
      setState(() => wallet = r);
    } catch (e) {
      setState(() => error = '$e');
    }
    if (mounted) setState(() => busy = false);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('Grow my pension')),
      body: RefreshIndicator(
        onRefresh: _refresh,
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
            Card(
              child: Padding(
                padding: const EdgeInsets.all(AppSpacing.x4),
                child: Column(children: [
                  Text('Retirement projection',
                      style: theme.textTheme.titleSmall),
                  TextField(
                      controller: balance,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(
                          labelText: 'Current RSA balance (₦)')),
                  TextField(
                      controller: monthly,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(
                          labelText: 'Monthly contribution (₦)')),
                  TextField(
                      controller: years,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(
                          labelText: 'Years to retirement')),
                  TextField(
                      controller: salary,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(
                          labelText: 'Monthly salary (₦)')),
                  const SizedBox(height: AppSpacing.x3),
                  FilledButton(
                      onPressed: busy ? null : _project,
                      child: Text(busy ? 'Working…' : 'Project')),
                  if (projection != null) ...[
                    const SizedBox(height: AppSpacing.x3),
                    Text(
                        'Projected: ${formatNaira(projection!['projected_balance_kobo'] as int)}',
                        style: theme.textTheme.titleMedium
                            ?.copyWith(fontWeight: FontWeight.bold)),
                    Text(
                        'Expected pension: ${formatNaira(projection!['expected_pension_kobo'] as int)}/mo'),
                    Text((projection!['on_track'] as bool)
                        ? 'You are on track.'
                        : 'Gap: ${formatNaira(projection!['gap_kobo'] as int)}/mo — add ${formatNaira(projection!['extra_monthly_kobo'] as int)}/mo'),
                  ],
                ]),
              ),
            ),
            Card(
              child: ListTile(
                leading: const Icon(Icons.trending_up),
                title: const Text('Auto-escalation'),
                subtitle: Text(rule != null
                    ? 'Rate ${(rule!['current_bps'] as int) / 100}% (cap ${(rule!['max_bps'] as int) / 100}%)'
                    : 'Increase your contribution 1% every year'),
                trailing: rule == null
                    ? TextButton(
                        onPressed: busy ? null : _turnOnEscalation,
                        child: const Text('Turn on'))
                    : Icon(Icons.check_circle,
                        color: AppColors.ok(context),
                        semanticLabel: 'Auto-escalation on'),
              ),
            ),
            Card(
              child: ListTile(
                leading: const Icon(Icons.savings_outlined),
                title: const Text('Round-ups'),
                subtitle: Text(wallet != null
                    ? 'This month: ${formatNaira(wallet!['swept_this_month_kobo'] as int)}'
                    : 'Round every spend up; the change goes to your RSA'),
                trailing: wallet == null
                    ? TextButton(
                        onPressed: busy ? null : _turnOnRoundups,
                        child: const Text('Turn on'))
                    : Icon(Icons.check_circle,
                        color: AppColors.ok(context),
                        semanticLabel: 'Round-ups on'),
              ),
            ),
            if (error.isNotEmpty)
              Text(error, style: TextStyle(color: theme.colorScheme.error)),
          ],
        ),
      ),
    );
  }
}
