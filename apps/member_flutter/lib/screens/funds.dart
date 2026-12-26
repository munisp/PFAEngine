import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';
import '../ux/skeleton.dart';

/// Funds screen: PenCom multi-fund glidepath (current fund, election,
/// switch history, first-time registration) plus live unit prices and
/// performance bps per fund (GET /api/v1/funds/performance).
class FundsScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const FundsScreen({super.key, required this.api, required this.memberId});

  @override
  State<FundsScreen> createState() => _FundsScreenState();
}

class _FundsScreenState extends State<FundsScreen> {
  Map<String, dynamic>? member;
  List<dynamic> switches = [];
  Map<String, FundPerf> perf = {};
  bool missing = false;
  bool busy = false;
  bool loading = true;
  String error = '';
  final _age = TextEditingController();

  @override
  void initState() {
    super.initState();
    _load();
    widget.api
        .fundPerformance()
        .then((p) => mounted ? setState(() => perf = p) : null)
        .catchError((_) => null);
  }

  Future<void> _load() async {
    try {
      final r = await widget.api.glidepathGet(widget.memberId);
      if (!mounted) return;
      setState(() {
        member = r['member'] as Map<String, dynamic>?;
        switches = (r['switches'] as List?) ?? [];
        missing = member == null;
        loading = false;
      });
    } catch (_) {
      if (!mounted) return;
      setState(() {
        missing = true;
        loading = false;
      });
    }
  }

  Future<void> _register() async {
    final age = int.tryParse(_age.text.trim());
    if (age == null || age <= 0) {
      setState(() => error = 'Enter your age in years');
      return;
    }
    setState(() {
      busy = true;
      error = '';
    });
    try {
      final m = await widget.api
          .glidepathRegister(widget.memberId, age, false, false);
      Haptics.success();
      setState(() {
        member = m;
        missing = false;
      });
    } catch (e) {
      setState(() => error = '$e');
    } finally {
      if (mounted) setState(() => busy = false);
    }
  }

  Future<void> _elect(String fund) async {
    setState(() {
      busy = true;
      error = '';
    });
    try {
      await widget.api.glidepathElect(widget.memberId, fund);
      Haptics.success();
      await _load();
    } catch (e) {
      setState(() => error = '$e');
    } finally {
      if (mounted) setState(() => busy = false);
    }
  }

  static const _funds = {
    'I': 'Fund I — aggressive (under 50, opt-in)',
    'II': 'Fund II — default growth (under 50)',
    'III': 'Fund III — pre-retirement (50+)',
    'IV': 'Fund IV — retiree',
  };

  String _perfLine(String fund) {
    final p = perf[fund] ?? perf['Fund $fund'];
    if (p == null) return '';
    final r12 = p.return12mBps;
    return 'Unit ${formatNaira(p.unitPriceKobo)}'
        '${r12 != null ? ' · 12m ${(r12 / 100).toStringAsFixed(2)}%' : ''}';
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('My fund')),
      body: RefreshIndicator(
        onRefresh: () async {
          await _load();
          Haptics.success();
        },
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
            if (loading) const SkeletonList(count: 2),
            if (!loading && missing)
              Card(
                child: Padding(
                  padding: const EdgeInsets.all(AppSpacing.x4),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                          'Register for the PenCom multi-fund lifecycle to see '
                          'and elect your fund.',
                          style: Theme.of(context).textTheme.titleSmall),
                      const SizedBox(height: AppSpacing.x2),
                      TextField(
                        controller: _age,
                        keyboardType: TextInputType.number,
                        decoration: const InputDecoration(
                            labelText: 'Your age (years)'),
                      ),
                      const SizedBox(height: AppSpacing.x2),
                      FilledButton(
                        onPressed: busy ? null : _register,
                        child: Text(busy ? 'Registering…' : 'Register'),
                      ),
                    ],
                  ),
                ),
              ),
            if (member != null)
              Card(
                child: ListTile(
                  leading: const Icon(Icons.verified_outlined),
                  title: Text('Current: Fund ${member!['fund']}'),
                  subtitle: Text('Age ${member!['age_years']}'),
                ),
              ),
            if (!loading) ...[
              const SizedBox(height: AppSpacing.x2),
              Text('Elect a fund:',
                  style: Theme.of(context).textTheme.titleSmall),
              ..._funds.entries.map((e) => Card(
                    child: ListTile(
                      title: Text(e.value),
                      subtitle: _perfLine(e.key).isEmpty
                          ? null
                          : Text(_perfLine(e.key)),
                      trailing: member != null && member!['fund'] == e.key
                          ? Icon(Icons.check_circle,
                              color: AppColors.ok(context),
                              semanticLabel: 'Current fund')
                          : TextButton(
                              onPressed: busy || member == null
                                  ? null
                                  : () => _elect(e.key),
                              child: const Text('Elect'),
                            ),
                    ),
                  )),
            ],
            if (switches.isNotEmpty) ...[
              const SizedBox(height: AppSpacing.x2),
              Text('Switch history',
                  style: Theme.of(context).textTheme.titleSmall),
              ...switches.map((s) => ListTile(
                  dense: true,
                  title: Text('Fund ${s['from']} → Fund ${s['to']}'))),
            ],
            if (error.isNotEmpty)
              Text(error,
                  style: TextStyle(color: Theme.of(context).colorScheme.error)),
          ],
        ),
      ),
    );
  }
}
