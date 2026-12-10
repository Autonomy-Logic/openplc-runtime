PROGRAM main
  VAR
    client : MQTT_CLIENT;
    reporter : MQTT_CLIENT;
    rep : MQTT_PUBLISH;
    report : BOOL;
    reported : BOOL;
    report_text : STRING(254);
  END_VAR

  client(ENABLE := TRUE, BROKER := 'broker.plant.local', CLIENT_ID := 'tls-cert-rsa', USERNAME := 'plc01', PASSWORD := 'Mq-pass-184', CA_CERT := 'plant-ca', CLIENT_CERT := 'plc01-cert', CLIENT_KEY := 'IT-CLIENT-KEY');
    reporter(ENABLE := TRUE, BROKER := '10.0.0.5', CLIENT_ID := 'tls-cert-rsa-r', TLS := FALSE);

    IF NOT reported AND NOT report AND reporter.CONNECTED THEN
      IF client.CONNECTED THEN
        report_text := 'connected';
        report := TRUE;
      ELSIF client.ERROR THEN
        report_text := CONCAT('err=', DINT_TO_STRING(client.ERROR_ID));
        report := TRUE;
      END_IF;
    END_IF;

    rep(CLIENT := reporter.CONNECTION, EXECUTE := report, TOPIC := 'plant/tls/tls-cert-rsa', PAYLOAD := report_text, QOS := 1);

    IF report AND (rep.DONE OR rep.ERROR) THEN
      reported := rep.DONE;
      report := FALSE;
    END_IF;
END_PROGRAM


CONFIGURATION Config0

  RESOURCE Res0 ON PLC
    TASK task0(INTERVAL := T#10ms,PRIORITY := 1);
    PROGRAM instance0 WITH task0 : main;
  END_RESOURCE
END_CONFIGURATION
