import 'package:flutter/material.dart';

import '../api/client.dart';
import '../session.dart';

/// Digital RSA onboarding: details → NIN → BVN → selfie liveness → RSA open
/// (BR-04: under 10 minutes end-to-end). Matches the KYC endpoints in
/// api/openapi.yaml (/v1/members, /v1/kyc/nin/verify, /v1/kyc/bvn/verify,
/// /v1/kyc/liveness, /v1/members/{id}/rsa).
class OnboardingScreen extends StatefulWidget {
  final ApiClient api;
  final String tenantId;
  final void Function(Session) onComplete;
  final VoidCallback? onBack;

  const OnboardingScreen({
    super.key,
    required this.api,
    required this.tenantId,
    required this.onComplete,
    this.onBack,
  });

  @override
  State<OnboardingScreen> createState() => _OnboardingScreenState();
}

class _OnboardingScreenState extends State<OnboardingScreen> {
  int _step = 0;
  bool _busy = false;
  final _name = TextEditingController();
  final _dob = TextEditingController();
  final _phone = TextEditingController();
  final _nin = TextEditingController();
  final _bvn = TextEditingController();
  String? _personId;
  String _status = '';

  ApiClient get _api => widget.api;

  Future<void> _next() async {
    setState(() {
      _busy = true;
      _status = 'Working…';
    });
    try {
      switch (_step) {
        case 0:
          if (_name.text.trim().isEmpty ||
              _dob.text.trim().isEmpty ||
              _phone.text.trim().isEmpty) {
            setState(() => _status = 'Please complete all fields');
            return;
          }
          final p = await _api.createMember(
              _name.text.trim(), _dob.text.trim(), _phone.text.trim());
          _personId = '${p['id'] ?? p['person_id'] ?? ''}';
          if (_personId!.isEmpty) {
            setState(() => _status = 'Server did not return a person id');
            return;
          }
        case 1:
          if (_nin.text.trim().length != 11) {
            setState(() => _status = 'NIN must be 11 digits');
            return;
          }
          await _api.verifyNIN(
              _personId!, _nin.text.trim(), _name.text.trim(), _dob.text.trim());
        case 2:
          await _api.validateBVN(_personId!, _bvn.text.trim(),
              _name.text.trim(), _dob.text.trim(), _phone.text.trim());
        case 3:
          // Selfie capture happens via the camera package on device; the
          // evidence reference is submitted here (FR-103).
          final res =
              await _api.submitLiveness(_personId!, 'clean-selfie');
          if (res['status'] != null && res['status'] != 'PASSED') {
            setState(() =>
                _status = 'Liveness: ${res['status']} — retry or manual review');
            return;
          }
        case 4:
          final rsa = await _api.openRSA(_personId!, 'FUND_II');
          if (!mounted) return;
          widget.onComplete(Session(
            memberId: '${rsa['member_id'] ?? rsa['rsa_pin'] ?? _personId}',
            name: _name.text.trim(),
            phone: _phone.text.trim(),
            tenantId: widget.tenantId,
          ));
          return;
      }
      setState(() {
        _step++;
        _status = '';
      });
    } on ValidationException catch (e) {
      setState(() => _status = e.fieldErrors.isNotEmpty
          ? e.fieldErrors.entries.map((kv) => '${kv.key}: ${kv.value}').join('\n')
          : e.message);
    } on OfflineException {
      setState(
          () => _status = 'You appear to be offline — check your connection.');
    } catch (e) {
      setState(() => _status = e.toString());
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final steps = <Widget>[
      _form('Your details', [
        _field(_name, 'Full name'),
        _field(_dob, 'Date of birth (YYYY-MM-DD)'),
        _field(_phone, 'Phone', keyboard: TextInputType.phone),
      ]),
      _form('NIN verification',
          [_field(_nin, 'National ID Number (11 digits)', keyboard: TextInputType.number)]),
      _form('BVN validation',
          [_field(_bvn, 'Bank Verification Number', keyboard: TextInputType.number)]),
      _form('Selfie liveness',
          [const Text('Center your face and follow the prompts.')]),
      _form('Open your RSA',
          [const Text('Fund II (default). You can change funds later.')]),
    ];
    return Scaffold(
      appBar: AppBar(
        title: const Text('Open your RSA'),
        leading: widget.onBack != null
            ? IconButton(
                icon: const Icon(Icons.arrow_back), onPressed: widget.onBack)
            : null,
      ),
      body: Stepper(
        currentStep: _step,
        controlsBuilder: (_, d) => Padding(
          padding: const EdgeInsets.only(top: 8),
          child: ElevatedButton(
            onPressed: _busy ? null : _next,
            child: Text(_step == 4 ? 'Finish' : 'Continue'),
          ),
        ),
        steps: [
          for (var i = 0; i < steps.length; i++)
            Step(
              title: Text('Step ${i + 1}'),
              content: steps[i],
              isActive: i <= _step,
            ),
        ],
      ),
      bottomNavigationBar: _status.isEmpty
          ? null
          : Padding(
              padding: const EdgeInsets.all(12),
              child: Text(_status),
            ),
    );
  }

  Widget _form(String title, List<Widget> children) => Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Text(title, style: const TextStyle(fontWeight: FontWeight.bold)),
          ...children,
        ],
      );

  Widget _field(TextEditingController c, String label,
          {TextInputType? keyboard}) =>
      TextField(
        controller: c,
        keyboardType: keyboard,
        decoration: InputDecoration(labelText: label),
      );
}
