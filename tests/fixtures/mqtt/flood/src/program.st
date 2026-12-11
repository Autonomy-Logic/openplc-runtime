PROGRAM main
  VAR
    client : MQTT_CLIENT;
    client2 : MQTT_CLIENT;
    pub : MQTT_PUBLISH;
    rep : MQTT_PUBLISH;
    sub : MQTT_SUBSCRIBE;
    unsub : MQTT_UNSUBSCRIBE;
    sub_go : BOOL;
    unsub_go : BOOL;
    lost_report_at : DINT;
    scans : DINT;
    enable1 : BOOL := TRUE;
    send : BOOL;
    payload : STRING(1024);
    step : DINT;
    p1_code : DINT := -1;
    tc55_at : DINT;
    saw_busy : DINT;
    saw_done : DINT;
    connected_at : DINT;
    was_connected : BOOL;
    lost : DINT;
    lost_code : DINT;
    report : BOOL;
    report_at : DINT;
    report_text : STRING(254);
    reported_login : BOOL;
    edges : DINT;
    state_report_at : DINT;
    rx_pending : BOOL;
    rx_text : STRING(254);
  END_VAR

  scans := scans + 1;

    IF 3 = 1 THEN
      IF connected_at > 0 AND scans >= connected_at + 6500 THEN
        enable1 := FALSE;
      END_IF;
      IF connected_at = 0 AND scans >= 1500 THEN
        enable1 := FALSE;
      END_IF;
    END_IF;

    client(ENABLE := enable1, BROKER := '10.0.0.5', CLIENT_ID := 'flood-a', USERNAME := '', PASSWORD := '', TLS := FALSE);
    client2(ENABLE := FALSE, BROKER := '10.0.0.5', CLIENT_ID := '', USERNAME := '', PASSWORD := '', TLS := FALSE);

    IF client.CONNECTED AND NOT was_connected THEN
      IF connected_at = 0 THEN
        connected_at := scans;
      END_IF;
      IF lost > 0 THEN
        report_at := scans + 200;
      END_IF;
    END_IF;
    IF was_connected AND NOT client.CONNECTED THEN
      lost := lost + 1;
      lost_code := client.ERROR_ID;
    END_IF;
    was_connected := client.CONNECTED;

    IF 3 = 1 THEN
      IF step = 0 AND scans >= 50 THEN
        IF client.CONNECTED = FALSE THEN
          payload := 'p1';
          send := TRUE;
          step := 1;
        ELSIF client.CONNECTED THEN
          step := 2;
        END_IF;
      ELSIF step = 2 AND client.CONNECTED THEN
        tc55_at := scans + 200;
        step := 3;
      ELSIF step = 3 AND scans >= tc55_at THEN
        payload := '{"temp":21.5,"run":true}';
        send := scans < tc55_at + 20;
      END_IF;
    ELSIF 3 = 2 THEN
      payload := 'tick';
      send := NOT send;
    ELSIF 3 = 3 THEN
      payload := '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';
      send := NOT send;
    END_IF;

    pub(CLIENT := client.CONNECTION, EXECUTE := send, TOPIC := 'plant/flood', PAYLOAD := payload, QOS := 1);

    IF (3 = 5 OR 3 = 6 OR 3 = 7) AND client.CONNECTED THEN
      sub_go := TRUE;
    END_IF;
    IF 3 = 8 AND client.CONNECTED AND edges < 20 THEN
      IF sub_go THEN
        sub_go := FALSE;
      ELSE
        sub_go := TRUE;
        edges := edges + 1;
        IF edges = 20 THEN
          state_report_at := scans + 200;
        END_IF;
      END_IF;
    END_IF;
    IF 3 = 9 THEN
      sub_go := client.CONNECTED;
    END_IF;
    sub(CLIENT := client.CONNECTION, EXECUTE := sub_go, TOPIC_FILTER := 'plant/+/cmd', QOS := 1);
    IF 3 = 9 AND step = 0 AND sub.SUBSCRIBED THEN
      unsub_go := TRUE;
      step := 1;
    END_IF;
    unsub(CLIENT := client.CONNECTION, EXECUTE := unsub_go, TOPIC_FILTER := 'plant/+/cmd');

    IF 3 = 1 THEN
      IF step = 1 AND (pub.ERROR OR pub.DONE) THEN
        p1_code := pub.ERROR_ID;
        send := FALSE;
        step := 2;
      ELSIF step = 3 THEN
        IF pub.BUSY THEN
          saw_busy := 1;
        END_IF;
        IF pub.DONE THEN
          saw_done := 1;
        END_IF;
        IF scans >= tc55_at + 20 AND (saw_done = 1 OR pub.ERROR OR scans >= tc55_at + 1200) THEN
          report_at := scans;
          step := 4;
        END_IF;
      END_IF;
      IF report_at > 0 AND scans >= report_at AND NOT report THEN
        report_text := CONCAT('p1=', DINT_TO_STRING(p1_code));
        report_text := CONCAT(report_text, ';busy=');
        report_text := CONCAT(report_text, DINT_TO_STRING(saw_busy));
        report_text := CONCAT(report_text, ';done=');
        report_text := CONCAT(report_text, DINT_TO_STRING(saw_done));
        report_text := CONCAT(report_text, ';lost=');
        report_text := CONCAT(report_text, DINT_TO_STRING(lost));
        report_text := CONCAT(report_text, ';lostcode=');
        report_text := CONCAT(report_text, DINT_TO_STRING(lost_code));
        report := TRUE;
        report_at := 0;
      END_IF;
    ELSIF 3 = 4 AND NOT reported_login AND NOT report THEN
      IF client.CONNECTED THEN
        report_text := 'connected';
        report := TRUE;
      ELSIF client.ERROR AND client2.CONNECTED THEN
        report_text := CONCAT('err=', DINT_TO_STRING(client.ERROR_ID));
        report := TRUE;
      END_IF;
    ELSIF 3 = 6 AND NOT report THEN
      IF sub.RECEIVED THEN
        report_text := CONCAT('rx=', sub.TOPIC);
        report_text := CONCAT(report_text, '=');
        report_text := CONCAT(report_text, sub.PAYLOAD);
        report := TRUE;
      ELSIF report_at > 0 AND scans >= report_at THEN
        report_text := CONCAT('lost=', DINT_TO_STRING(lost));
        report_text := CONCAT(report_text, ';lostcode=');
        report_text := CONCAT(report_text, DINT_TO_STRING(lost_code));
        report := TRUE;
        report_at := 0;
      END_IF;
    ELSIF 3 = 7 AND NOT report AND sub.SUBSCRIBED AND scans >= lost_report_at THEN
      report_text := CONCAT('lostcount=', DINT_TO_STRING(UDINT_TO_DINT(sub.LOST_COUNT)));
      report_text := CONCAT(report_text, ';err=');
      report_text := CONCAT(report_text, DINT_TO_STRING(sub.ERROR_ID));
      report := TRUE;
      lost_report_at := scans + 100;
    ELSIF 3 = 8 THEN
      IF sub.RECEIVED THEN
        rx_text := CONCAT('rx=', sub.TOPIC);
        rx_text := CONCAT(rx_text, '=');
        rx_text := CONCAT(rx_text, sub.PAYLOAD);
        rx_pending := TRUE;
      END_IF;
      IF NOT report AND NOT rep.DONE AND NOT rep.ERROR THEN
        IF state_report_at > 0 AND scans >= state_report_at THEN
          IF sub.SUBSCRIBED THEN
            report_text := 'sub=1;err=';
          ELSE
            report_text := 'sub=0;err=';
          END_IF;
          report_text := CONCAT(report_text, DINT_TO_STRING(sub.ERROR_ID));
          report := TRUE;
          state_report_at := 0;
        ELSIF rx_pending AND state_report_at = 0 THEN
          report_text := rx_text;
          report := TRUE;
          rx_pending := FALSE;
        END_IF;
      END_IF;
    ELSIF 3 = 9 THEN
      IF sub.RECEIVED THEN
        rx_text := CONCAT('rx=', sub.TOPIC);
        rx_text := CONCAT(rx_text, '=');
        rx_text := CONCAT(rx_text, sub.PAYLOAD);
        rx_pending := TRUE;
      END_IF;
      IF step = 1 AND unsub.DONE THEN
        unsub_go := FALSE;
        enable1 := FALSE;
        state_report_at := scans + 100;
        step := 2;
      ELSIF step = 2 AND scans >= state_report_at THEN
        IF sub.SUBSCRIBED THEN
          report_text := 'sub=1;err=';
        ELSE
          report_text := 'sub=0;err=';
        END_IF;
        report_text := CONCAT(report_text, DINT_TO_STRING(sub.ERROR_ID));
        enable1 := TRUE;
        step := 3;
      ELSIF step >= 3 AND client.CONNECTED AND NOT report AND NOT rep.DONE AND NOT rep.ERROR THEN
        IF step = 3 THEN
          report := TRUE;
          step := 4;
        ELSIF rx_pending THEN
          report_text := rx_text;
          report := TRUE;
          rx_pending := FALSE;
        END_IF;
      END_IF;
    END_IF;

    rep(CLIENT := client.CONNECTION, EXECUTE := report, TOPIC := 'plant/line1/report', PAYLOAD := report_text, QOS := 1);

    IF report AND (rep.DONE OR rep.ERROR) THEN
      report := FALSE;
      IF 3 = 4 THEN
        reported_login := TRUE;
      END_IF;
    END_IF;
END_PROGRAM


CONFIGURATION Config0

  RESOURCE Res0 ON PLC
    TASK task0(INTERVAL := T#10ms,PRIORITY := 1);
    PROGRAM instance0 WITH task0 : main;
  END_RESOURCE
END_CONFIGURATION
