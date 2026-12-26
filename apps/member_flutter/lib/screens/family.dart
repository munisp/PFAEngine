import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';

/// isNominationStale flags nominations due for re-confirmation (G13). The
/// API exposes next_reconfirm_due (the ~12-month reconfirmation cycle) but
/// no updated_at timestamp, so staleness is derived from the due date being
/// in the past — documented limitation, not a contract change.
bool isNominationStale(Map<String, dynamic> nomination) {
  if (nomination['superseded'] == true) return false;
  final due = DateTime.tryParse('${nomination['next_reconfirm_due'] ?? ''}');
  return due != null && due.isBefore(DateTime.now());
}

/// Family screen: next-of-kin nominations (versioned, shares total 100%).
class FamilyScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const FamilyScreen({super.key, required this.api, required this.memberId});

  @override
  State<FamilyScreen> createState() => _FamilyScreenState();
}

class _FamilyScreenState extends State<FamilyScreen> {
  Map<String, dynamic>? nomination;
  final name = TextEditingController();
  final relationship = TextEditingController();
  final phone = TextEditingController();
  String error = '';
  String ok = '';
  bool saving = false;

  @override
  void initState() {
    super.initState();
    _refresh();
  }

  Future<void> _refresh() async {
    try {
      final r = await widget.api.successionGet(widget.memberId);
      if (mounted) setState(() => nomination = r);
    } catch (_) {/* no nomination yet — the form below still works */}
  }

  Future<void> _save() async {
    setState(() {
      error = '';
      ok = '';
      saving = true;
    });
    try {
      final r = await widget.api.successionNominate(widget.memberId, [{
        'name': name.text,
        'relationship': relationship.text,
        'phone': phone.text,
        'share_bps': 10000,
      }]);
      Haptics.success();
      setState(() {
        nomination = r;
        ok = 'Nomination saved (v${r['version']})';
      });
    } catch (e) {
      setState(() => error = '$e');
    }
    if (mounted) setState(() => saving = false);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('Next of kin')),
      body: RefreshIndicator(
        onRefresh: _refresh,
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
            if (nomination != null && isNominationStale(nomination!))
              Card(
                color: theme.colorScheme.tertiaryContainer,
                child: Padding(
                  padding: const EdgeInsets.all(AppSpacing.x3),
                  child: Text(
                    'Your nominee details don pass 1 year — confirm say e '
                    'still correct.',
                    style: TextStyle(
                        color: theme.colorScheme.onTertiaryContainer),
                  ),
                ),
              ),
            if (nomination != null)
              Card(
                child: Padding(
                  padding: const EdgeInsets.all(AppSpacing.x4),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text('Current nomination (v${nomination!['version']})',
                          style: theme.textTheme.titleSmall),
                      ...((nomination!['beneficiaries'] as List?) ?? [])
                          .map((b) {
                        final ben = b as Map<String, dynamic>;
                        return Text(
                            '${ben['name']} (${ben['relationship']}) — ${(ben['share_bps'] as int) / 100}%');
                      }),
                    ],
                  ),
                ),
              ),
            const SizedBox(height: AppSpacing.x3),
            Text('Update nomination', style: theme.textTheme.titleSmall),
            TextField(
                controller: name,
                decoration: const InputDecoration(labelText: 'Full name')),
            TextField(
                controller: relationship,
                decoration: const InputDecoration(labelText: 'Relationship')),
            TextField(
                controller: phone,
                keyboardType: TextInputType.phone,
                decoration: const InputDecoration(labelText: 'Phone')),
            const SizedBox(height: AppSpacing.x3),
            FilledButton(
                onPressed: saving ? null : _save,
                child: Text(saving ? 'Saving…' : 'Save (100% share)')),
            if (ok.isNotEmpty)
              Padding(
                padding: const EdgeInsets.only(top: AppSpacing.x2),
                child: Text(ok, style: TextStyle(color: AppColors.ok(context))),
              ),
            if (error.isNotEmpty)
              Padding(
                padding: const EdgeInsets.only(top: AppSpacing.x2),
                child: Text(error,
                    style: TextStyle(color: theme.colorScheme.error)),
              ),
          ],
        ),
      ),
    );
  }
}
