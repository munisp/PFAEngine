import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';

import 'package:pfaengine_member/api/cache.dart';
import 'package:pfaengine_member/api/client.dart';
import 'package:pfaengine_member/main.dart';
import 'package:pfaengine_member/screens/statement.dart';
import 'package:pfaengine_member/screens/updates.dart';
import 'package:pfaengine_member/session.dart';
import 'package:pfaengine_member/theme/tenant_theme.dart';

/// Mock gateway covering the routes the dashboard shell touches.
MockClient gatewayMock() => MockClient((req) async {
      http.Response json(Object body, [int status = 200]) =>
          http.Response(jsonEncode(body), status,
              headers: {'content-type': 'application/json'});
      switch (req.url.path) {
        case '/api/v1/members/m-1/balance':
          return json({'member_id': 'm-1', 'balance_kobo': 987650});
        case '/api/v1/members/m-1/statement':
          return json({
            'id': 'st-1',
            'member_name': 'Ada',
            'rsa_pin': 'm-1',
            'period': '2025Q4',
            'opening_kobo': 900000,
            'closing_kobo': 987650,
            'holdings': [
              {'fund_id': 'Fund II', 'units': 10.0}
            ],
            'transactions': [
              {
                'date': '2025-11-15',
                'description': 'Nov salary',
                'amount_kobo': 87650,
                'balance_kobo': 987650,
              }
            ],
            'verify_code': 'code-123',
            'generated_at': '2025-12-01T00:00:00Z',
          });
        case '/api/v1/funds/performance':
          return json({'performance': {}});
        case '/api/v1/news':
          return json({
            'articles': [
              {
                'id': 'a1',
                'title': 'PenCom circular',
                'body': 'Body text',
                'category': 'PENCOM_NOTICE',
                'pinned': true,
                'published_at': '2025-12-01',
              }
            ]
          });
        case '/api/v1/glidepath/members':
          return json({'member': null, 'switches': []});
        case '/api/v1/escalation/rules':
          return json({'rules': []});
        case '/api/v1/roundup/wallets':
          return json({'wallet': null, 'sweeps': []});
        case '/api/v1/succession/nominations':
          return http.Response('not found', 404);
        case '/api/v1/members/unknown/balance':
          return json({'error': 'unknown member', 'code': 'NOT_FOUND'}, 404);
        default:
          return http.Response('not found', 404);
      }
    });

Widget appUnderTest({SessionStore? sessionStore}) {
  final api = ApiClient(
    baseUrl: 'http://gateway.test',
    tenantId: 'demo-pfa',
    client: gatewayMock(),
    maxRetries: 0,
  );
  return PFAApp(
    tenantId: 'demo-pfa',
    apiBase: 'http://gateway.test',
    tenantTheme: TenantTheme.demo(),
    sessionStore: sessionStore ?? MemorySessionStore(),
    cacheStore: MemoryCacheStore(),
    apiOverride: api,
  );
}

void main() {
  testWidgets('app boots to login when there is no session', (tester) async {
    await tester.pumpWidget(appUnderTest());
    await tester.pumpAndSettle();
    expect(find.text('Welcome back'), findsOneWidget);
    expect(find.text('RSA PIN'), findsOneWidget);
  });

  testWidgets('signed-in member lands on the tabbed shell with balance',
      (tester) async {
    final store = MemorySessionStore()
      ..value = const Session(
          memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa');
    await tester.pumpWidget(appUnderTest(sessionStore: store));
    await tester.pumpAndSettle();
    // Tab bar present.
    expect(find.text('Home'), findsOneWidget);
    expect(find.text('Grow'), findsOneWidget);
    expect(find.text('Funds'), findsOneWidget);
    expect(find.text('Family'), findsOneWidget);
    expect(find.text('More'), findsOneWidget);
    // Dashboard loaded from the mock gateway.
    expect(find.text('My Pension'), findsOneWidget);
    expect(find.text(formatNaira(987650)), findsWidgets);
  });

  testWidgets('bad RSA PIN shows an inline error', (tester) async {
    await tester.pumpWidget(appUnderTest());
    await tester.pumpAndSettle();
    await tester.enterText(
        find.widgetWithText(TextField, 'RSA PIN'), 'unknown');
    await tester.enterText(
        find.widgetWithText(TextField, 'Phone number'), '0803');
    // Invoke the button handler directly: the sandbox Flutter build is
    // missing the ink_sparkle shader asset that pointer taps trigger.
    final button = tester
        .widget<FilledButton>(find.widgetWithText(FilledButton, 'Sign in'));
    button.onPressed!();
    await tester.pumpAndSettle();
    expect(find.textContaining('RSA not found'), findsOneWidget);
  });

  testWidgets('More tab navigates to statements and news', (tester) async {
    final store = MemorySessionStore()
      ..value = const Session(
          memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa');
    await tester.pumpWidget(appUnderTest(sessionStore: store));
    await tester.pumpAndSettle();
    // Drive the nav handler directly (sandbox build lacks the ink_sparkle
    // shader asset that pointer taps trigger).
    tester
        .widget<NavigationBar>(find.byType(NavigationBar))
        .onDestinationSelected!(4);
    await tester.pumpAndSettle();
    // The More list grew in Wave 9 — scroll the entry into view first.
    await tester.scrollUntilVisible(find.text('Statements'), 100,
        scrollable: find.byType(Scrollable));
    await tester.pumpAndSettle();
    expect(find.text('Statements'), findsOneWidget);

    tester
        .widget<ListTile>(find.widgetWithText(ListTile, 'Statements'))
        .onTap!();
    await tester.pumpAndSettle();
    expect(find.text('Verification code'), findsOneWidget);
    expect(find.text('code-123'), findsOneWidget);
  });

  testWidgets('statement screen renders payload + QR verify code',
      (tester) async {
    final api = ApiClient(
      baseUrl: 'http://gateway.test',
      tenantId: 'demo-pfa',
      client: gatewayMock(),
      maxRetries: 0,
    );
    await tester.pumpWidget(MaterialApp(
        home: StatementScreen(
            api: api, memberId: 'm-1', cache: MemoryCacheStore())));
    await tester.pumpAndSettle();
    expect(find.text('Opening balance'), findsOneWidget);
    expect(find.text('Closing balance'), findsOneWidget);
    expect(find.text('Nov salary'), findsOneWidget);
    expect(find.text('Fund II'), findsOneWidget);
  });

  testWidgets('updates screen renders the pinned article', (tester) async {
    final api = ApiClient(
      baseUrl: 'http://gateway.test',
      tenantId: 'demo-pfa',
      client: gatewayMock(),
      maxRetries: 0,
    );
    await tester.pumpWidget(MaterialApp(home: UpdatesScreen(api: api)));
    await tester.pumpAndSettle();
    expect(find.text('PenCom circular'), findsOneWidget);
  });

  test('tenant theme parses white-label JSON', () {
    final t = TenantTheme.fromJson(const {
      'app_name': 'Acme Pensions',
      'primary': '#112233',
      'secondary': '#445566',
    });
    expect(t.appName, 'Acme Pensions');
    expect(t.primary, const Color(0xFF112233));
    expect(t.secondary, const Color(0xFF445566));
  });

  test('session round-trips through the store', () async {
    final store = MemorySessionStore();
    const s = Session(
        memberId: 'm-1',
        name: 'Ada',
        phone: '0803',
        tenantId: 'demo-pfa',
        token: 'tok');
    await store.write(s);
    final back = await store.read();
    expect(back!.memberId, 'm-1');
    expect(back.token, 'tok');
    await store.clear();
    expect(await store.read(), isNull);
  });
}
