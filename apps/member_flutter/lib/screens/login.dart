import 'package:flutter/material.dart';

import '../api/client.dart';
import '../session.dart';
import '../ux/haptics.dart';

/// Login screen — mirrors the member PWA flow: the member signs in with
/// their RSA PIN (the member ID in this deployment) plus phone number; a
/// successful balance read confirms the RSA exists under this tenant. When
/// the gateway later issues bearer tokens, the token is captured on session
/// creation and attached to every subsequent call by [ApiClient].
class LoginScreen extends StatefulWidget {
  final ApiClient api;
  final String tenantId;
  final void Function(Session) onSession;
  final VoidCallback onOnboard;

  const LoginScreen({
    super.key,
    required this.api,
    required this.tenantId,
    required this.onSession,
    required this.onOnboard,
  });

  @override
  State<LoginScreen> createState() => _LoginScreenState();
}

class _LoginScreenState extends State<LoginScreen> {
  final _pin = TextEditingController();
  final _phone = TextEditingController();
  bool _busy = false;
  String _error = '';

  Future<void> _signIn() async {
    final pin = _pin.text.trim();
    final phone = _phone.text.trim();
    if (pin.isEmpty || phone.isEmpty) return;
    setState(() {
      _busy = true;
      _error = '';
    });
    try {
      final bal = await widget.api.balance(pin);
      Haptics.success();
      widget.onSession(Session(
        memberId: bal.memberId.isNotEmpty ? bal.memberId : pin,
        name: '',
        phone: phone,
        tenantId: widget.tenantId,
        token: widget.api.bearerToken,
      ));
    } on OfflineException {
      setState(() =>
          _error = 'You appear to be offline. Check your connection and try again.');
    } on SessionExpiredException {
      setState(() => _error = 'Session expired — please sign in again.');
    } on ApiException catch (e) {
      setState(() => _error = e.statusCode == 404
          ? 'RSA not found. Check your PIN or open an account below.'
          : 'Sign-in failed (${e.message})');
    } catch (e) {
      setState(() => _error = '$e');
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      body: SafeArea(
        child: Center(
          child: SingleChildScrollView(
            padding: const EdgeInsets.all(24),
            child: ConstrainedBox(
              constraints: const BoxConstraints(maxWidth: 420),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  Text('Welcome back',
                      style: Theme.of(context).textTheme.headlineMedium,
                      textAlign: TextAlign.center),
                  const SizedBox(height: 4),
                  Text('Sign in to your Retirement Savings Account',
                      style: Theme.of(context).textTheme.bodyMedium,
                      textAlign: TextAlign.center),
                  const SizedBox(height: 24),
                  if (_error.isNotEmpty)
                    Card(
                      color: Theme.of(context).colorScheme.errorContainer,
                      child: Padding(
                        padding: const EdgeInsets.all(12),
                        child: Text(_error,
                            style: TextStyle(
                                color: Theme.of(context)
                                    .colorScheme
                                    .onErrorContainer)),
                      ),
                    ),
                  TextField(
                    controller: _pin,
                    decoration: const InputDecoration(labelText: 'RSA PIN'),
                    textInputAction: TextInputAction.next,
                    autofillHints: const [AutofillHints.username],
                  ),
                  const SizedBox(height: 12),
                  TextField(
                    controller: _phone,
                    decoration: const InputDecoration(labelText: 'Phone number'),
                    keyboardType: TextInputType.phone,
                    textInputAction: TextInputAction.done,
                    onSubmitted: (_) => _signIn(),
                  ),
                  const SizedBox(height: 20),
                  FilledButton(
                    onPressed: _busy ? null : _signIn,
                    child: _busy
                        ? const SizedBox(
                            height: 20,
                            width: 20,
                            child: CircularProgressIndicator(strokeWidth: 2))
                        : const Text('Sign in'),
                  ),
                  const SizedBox(height: 8),
                  TextButton(
                    onPressed: _busy ? null : widget.onOnboard,
                    child: const Text('New here? Open your RSA'),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
