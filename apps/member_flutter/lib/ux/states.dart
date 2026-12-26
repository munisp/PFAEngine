import 'package:flutter/material.dart';

import '../theme.dart';

/// Human-centered state views: every screen renders one of these instead
/// of a bare spinner or a raw exception string. Copy is plain-language
/// (the app's voice mixes English and Nigerian Pidgin, matching the PWA)
/// and always tells the member what happened and what they can do next.
class StateView extends StatelessWidget {
  final IconData icon;
  final String title;
  final String body;
  final String? retryLabel;
  final VoidCallback? onRetry;

  const StateView({
    super.key,
    required this.icon,
    required this.title,
    required this.body,
    this.retryLabel,
    this.onRetry,
  });

  /// No content yet — this is a good thing, not a failure.
  const StateView.empty({
    super.key,
    required this.title,
    required this.body,
  })  : icon = Icons.inbox_outlined,
        retryLabel = null,
        onRetry = null;

  /// The device has no connection and there is nothing cached to show.
  const StateView.offline({
    super.key,
    this.retryLabel = 'Try again',
    this.onRetry,
  })  : icon = Icons.wifi_off_outlined,
        title = 'You are offline',
        body = 'Check your connection. Anything you already viewed is '
            'still saved on this phone.';

  /// Something went wrong on our side or the gateway's.
  const StateView.error({
    super.key,
    required this.body,
    this.retryLabel = 'Try again',
    this.onRetry,
  })  : icon = Icons.error_outline,
        title = 'Something went wrong';

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(AppSpacing.x6),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(icon, size: 48, color: theme.colorScheme.onSurfaceVariant),
            const SizedBox(height: AppSpacing.x3),
            Text(title,
                style: theme.textTheme.titleMedium, textAlign: TextAlign.center),
            const SizedBox(height: AppSpacing.x2),
            Text(
              body,
              style: theme.textTheme.bodyMedium
                  ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
              textAlign: TextAlign.center,
            ),
            if (onRetry != null) ...[
              const SizedBox(height: AppSpacing.x4),
              FilledButton.tonalIcon(
                onPressed: onRetry,
                icon: const Icon(Icons.refresh),
                label: Text(retryLabel ?? 'Try again'),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

/// Slim banner shown above stale content: data is on screen (offline-first)
/// but the member deserves to know when it was captured.
class OfflineBanner extends StatelessWidget {
  final DateTime? cachedAt;
  const OfflineBanner({super.key, this.cachedAt});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Semantics(
      liveRegion: true,
      label: 'Offline. Showing saved data.',
      child: Card(
        color: theme.colorScheme.tertiaryContainer,
        child: Padding(
          padding: const EdgeInsets.all(AppSpacing.x3),
          child: Row(
            children: [
              Icon(Icons.wifi_off_outlined,
                  size: 18, color: theme.colorScheme.onTertiaryContainer),
              const SizedBox(width: AppSpacing.x2),
              Expanded(
                child: Text(
                  'Offline — showing saved data'
                  '${cachedAt != null ? ' from ${cachedAt!.toLocal().toString().substring(0, 16)}' : ''}.',
                  style:
                      TextStyle(color: theme.colorScheme.onTertiaryContainer),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
