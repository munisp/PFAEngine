import 'package:flutter/material.dart';

import '../api/cache.dart';
import '../api/client.dart';
import '../security/bio_gate.dart';
import '../session.dart';
import '../settings.dart';
import '../ux/haptics.dart';
import 'claims.dart';
import 'contributions.dart';
import 'dashboard.dart';
import 'family.dart';
import 'funds.dart';
import 'grow.dart';
import 'projection.dart';
import 'settings.dart';
import 'statement.dart';
import 'support.dart';
import 'topup.dart';
import 'transfer_tracking.dart';
import 'updates.dart';

/// Tabbed main shell for the signed-in member. Primary tabs mirror the PWA
/// nav (Dashboard, Grow, Funds, Family); everything else lives under More.
class MainShell extends StatefulWidget {
  final ApiClient api;
  final Session session;
  final CacheStore cache;
  final AppSettings settings;
  final BioGate bioGate;
  final VoidCallback onSignOut;

  const MainShell({
    super.key,
    required this.api,
    required this.session,
    required this.cache,
    required this.settings,
    required this.bioGate,
    required this.onSignOut,
  });

  @override
  State<MainShell> createState() => _MainShellState();
}

class _MainShellState extends State<MainShell> {
  int _tab = 0;

  String get memberId => widget.session.memberId;

  void _open(Widget screen) {
    Navigator.of(context).push(MaterialPageRoute(builder: (_) => screen));
  }

  @override
  Widget build(BuildContext context) {
    final tabs = <Widget>[
      DashboardScreen(
          api: widget.api, memberId: memberId, cache: widget.cache),
      GrowScreen(api: widget.api, memberId: memberId),
      FundsScreen(api: widget.api, memberId: memberId),
      FamilyScreen(api: widget.api, memberId: memberId),
      _MoreTab(
        session: widget.session,
        onSignOut: widget.onSignOut,
        entries: [
          _MoreEntry(Icons.query_stats, 'Wetin my pension go be?',
              () => _open(ProjectionScreen(api: widget.api, memberId: memberId))),
          _MoreEntry(Icons.add_card, 'Top up my pension',
              () => _open(TopUpScreen(
                  api: widget.api, memberId: memberId, cache: widget.cache))),
          _MoreEntry(Icons.swap_horiz, 'Track my transfer',
              () => _open(TransferTrackingScreen(api: widget.api))),
          _MoreEntry(Icons.receipt_long, 'Contributions',
              () => _open(ContributionsScreen(api: widget.api, memberId: memberId))),
          _MoreEntry(Icons.description, 'Statements',
              () => _open(StatementScreen(
                  api: widget.api, memberId: memberId, cache: widget.cache))),
          _MoreEntry(Icons.assignment_turned_in, 'Retirement claim',
              () => _open(ClaimsScreen(api: widget.api, rsaId: memberId))),
          _MoreEntry(Icons.support_agent, 'Support & complaints',
              () => _open(SupportScreen(api: widget.api, memberId: memberId))),
          _MoreEntry(Icons.campaign, 'News & updates',
              () => _open(UpdatesScreen(api: widget.api))),
          _MoreEntry(Icons.settings_outlined, 'App settings',
              () => _open(SettingsScreen(
                  settings: widget.settings, bioGate: widget.bioGate))),
        ],
      ),
    ];

    return Scaffold(
      body: IndexedStack(index: _tab, children: tabs),
      bottomNavigationBar: NavigationBar(
        selectedIndex: _tab,
        onDestinationSelected: (i) {
          Haptics.select();
          setState(() => _tab = i);
        },
        destinations: const [
          NavigationDestination(
              icon: Icon(Icons.home_outlined),
              selectedIcon: Icon(Icons.home),
              label: 'Home'),
          NavigationDestination(
              icon: Icon(Icons.trending_up), label: 'Grow'),
          NavigationDestination(
              icon: Icon(Icons.pie_chart_outline),
              selectedIcon: Icon(Icons.pie_chart),
              label: 'Funds'),
          NavigationDestination(
              icon: Icon(Icons.family_restroom_outlined),
              selectedIcon: Icon(Icons.family_restroom),
              label: 'Family'),
          NavigationDestination(icon: Icon(Icons.more_horiz), label: 'More'),
        ],
      ),
    );
  }
}

class _MoreEntry {
  final IconData icon;
  final String label;
  final VoidCallback onTap;
  const _MoreEntry(this.icon, this.label, this.onTap);
}

class _MoreTab extends StatelessWidget {
  final Session session;
  final VoidCallback onSignOut;
  final List<_MoreEntry> entries;

  const _MoreTab({
    required this.session,
    required this.onSignOut,
    required this.entries,
  });

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('More options')),
      body: ListView(
        children: [
          ListTile(
            leading: const Icon(Icons.account_circle_outlined),
            title: Text(session.name.isNotEmpty ? session.name : session.memberId),
            subtitle: Text('${session.tenantId} · ${session.phone}'),
          ),
          const Divider(),
          for (final e in entries)
            ListTile(
              leading: Icon(e.icon),
              title: Text(e.label),
              trailing: const Icon(Icons.chevron_right),
              onTap: () {
                Haptics.select();
                e.onTap();
              },
            ),
          const Divider(),
          ListTile(
            leading: const Icon(Icons.logout),
            title: const Text('Sign out'),
            onTap: () {
              Haptics.warning();
              onSignOut();
            },
          ),
        ],
      ),
    );
  }
}
