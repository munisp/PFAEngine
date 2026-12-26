import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';

/// Claims screen: fast-track retirement claim checklist (straight-through
/// processing at 100/100) plus benefit application submission
/// (POST /api/v1/claims — lump sum, programmed withdrawal, annuity, etc.).
class ClaimsScreen extends StatefulWidget {
  final ApiClient api;
  final String rsaId;
  const ClaimsScreen({super.key, required this.api, required this.rsaId});

  @override
  State<ClaimsScreen> createState() => _ClaimsScreenState();
}

class _ClaimsScreenState extends State<ClaimsScreen> {
  Map<String, dynamic>? pack;
  String error = '';
  String notice = '';
  bool busy = false;
  String benefitType = 'LUMP_SUM';
  final _note = TextEditingController();

  static const _benefitTypes = {
    'LUMP_SUM': 'Lump sum + programmed withdrawal',
    'PROGRAMMED_WITHDRAWAL': 'Programmed withdrawal',
    'ANNUITY': 'Annuity handoff',
    'INVALIDITY': 'Invalidity',
    'DEATH': 'Death benefit (next of kin)',
  };

  Future<void> _open() async {
    setState(() {
      busy = true;
      error = '';
    });
    try {
      final r = await widget.api.claimsOpen(widget.rsaId);
      setState(() => pack = r);
    } catch (e) {
      setState(() => error = '$e');
    } finally {
      setState(() => busy = false);
    }
  }

  Future<void> _complete(String item) async {
    try {
      final r = await widget.api.claimsComplete(widget.rsaId, item);
      setState(() => pack = r);
    } catch (e) {
      setState(() => error = '$e');
    }
  }

  Future<void> _submit() async {
    setState(() {
      busy = true;
      error = '';
      notice = '';
    });
    try {
      final r = await widget.api.claimSubmit(
          widget.rsaId, benefitType, {'note': _note.text.trim()});
      Haptics.success();
      setState(() => notice =
          'Application submitted${r['id'] != null ? ' — reference ${r['id']}' : ''}. '
          'Track progress in Support & complaints.');
      _note.clear();
    } catch (e) {
      setState(() => error = '$e');
    } finally {
      setState(() => busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Retirement claim')),
      body: ListView(
        padding: const EdgeInsets.all(16),
        children: [
          if (error.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(bottom: 8),
              child: Text(error, style: const TextStyle(color: Colors.red)),
            ),
          if (notice.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(bottom: 8),
              child: Text(notice, style: const TextStyle(color: Colors.green)),
            ),
          if (pack == null)
            Center(
              child: FilledButton(
                onPressed: busy ? null : _open,
                child: const Text('Start my claim pack'),
              ),
            )
          else ...[
            Text('Completeness: ${pack!['score']}/100',
                style: const TextStyle(
                    fontSize: 18, fontWeight: FontWeight.bold)),
            const SizedBox(height: 8),
            LinearProgressIndicator(
                value: ((pack!['score'] as num?) ?? 0) / 100),
            const SizedBox(height: 12),
            ...((pack!['items'] as List?) ?? []).map((it) {
              final item = it as Map<String, dynamic>;
              return CheckboxListTile(
                title: Text('${item['label']}'),
                value: item['done'] == true,
                onChanged: item['done'] == true
                    ? null
                    : (_) => _complete('${item['label']}'),
              );
            }),
            if (pack!['stp'] == true)
              Card(
                color: AppColors.ok(context),
                child: const Padding(
                  padding: EdgeInsets.all(AppSpacing.x3),
                  child: Text(
                      'Complete — eligible for straight-through processing.',
                      style: TextStyle(color: Colors.white)),
                ),
              ),
          ],
          const Divider(height: 32),
          const Text('Submit a benefit application',
              style: TextStyle(fontWeight: FontWeight.bold)),
          const SizedBox(height: 8),
          DropdownButtonFormField<String>(
            initialValue: benefitType,
            decoration: const InputDecoration(labelText: 'Benefit type'),
            items: [
              for (final e in _benefitTypes.entries)
                DropdownMenuItem(value: e.key, child: Text(e.value)),
            ],
            onChanged: (v) =>
                setState(() => benefitType = v ?? 'LUMP_SUM'),
          ),
          TextField(
            controller: _note,
            decoration:
                const InputDecoration(labelText: 'Note (optional)'),
            maxLines: 2,
          ),
          const SizedBox(height: 8),
          FilledButton(
            onPressed: busy ? null : _submit,
            child: const Text('Submit application'),
          ),
        ],
      ),
    );
  }
}
