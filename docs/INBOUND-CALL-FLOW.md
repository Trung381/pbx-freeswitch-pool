# Luồng cuộc gọi vào và đổ chuông ext 1099

## 1. Đường đi

```
Nhà mạng (oneconnect) ──5080──► OpenSIPS (SBC) ──15080──► FreeSWITCH (profile external)
   dialplan public: inbound_02899962638 / inbound_02483801899
        ├─ pre_answer, ghi âm (record_session → tenant_1/<ngày>/<uuid>.wav)
        └─ transfer 1099 XML default
   dialplan default: Local_Extension  (regex ^(10[0-9]{2})$)
        1. set hangup_after_bridge=true
        2. set originate_timeout=45
        3. lua  (đoạn "đánh thức & chọn cách đổ chuông", mô tả bên dưới)
        4. bridge user/$1@td1.tekomi.vn
```

Số 02899962638 và 02483801899 đổ chuông ext 1099; số 0963100026 chuyển tới callbot qua trunk
riêng (hiện lỗi phía nhà cung cấp).

## 2. Vấn đề đã gặp (2026-12-03)

Trước đây bước 3 luôn chờ app báo "sẵn sàng" tối đa 12 giây (120 × 0,1 giây) mỗi khi
gateway push còn sống, bất kể ext đã có thiết bị đăng ký sẵn hay chưa. Trong lúc chờ,
người gọi nghe **im lặng** nên thường cúp trước khi 1099 kịp đổ chuông (log FreeSWITCH
ghi `ORIGINATOR_CANCEL` sau khoảng 4–11 giây).

## 3. Logic mới

Đoạn Lua (action id 42 của extension `Local_Extension`, ngữ cảnh `default`):

1. Đếm các thiết bị đang đăng ký của ext bằng
   `sofia status profile internal reg <ext>`:
   - Contact có `pn-prid` → **thiết bị push** (iPhone/Android dùng PushKit/FCM).
   - Contact còn lại → **thiết bị sống** (Zoiper, máy bàn…).
2. Đặt `ringback` / `transfer_ringback` = `%(1000,3000,425)` để người gọi nghe nhạc chuông
   khi lệnh `bridge` đang đổ chuông.
3. Nếu gateway push còn sống (biến toàn cục `miphone_gw_hb` mới hơn 30 giây):
   - Luôn bắn sự kiện `CUSTOM miphone::wake` để gateway gửi push đánh thức app.
   - **Chỉ chờ** khi ext **không có thiết bị sống** nào: chờ tối đa **5 giây** cho tới khi
     gateway đặt `miphone_ready`, và trong lúc chờ phát tiếng chuông (425 Hz, 1 giây mỗi 4 giây)
     để người gọi không nghe im lặng.
   - Nếu đã có thiết bị sống: **đổ chuông ngay**, không chờ.
4. Ghi log `miphone-wake user=<ext> live=<n> push=<n>` để kiểm tra.

Lưu ý: nếu ext chỉ có iPhone (push) và app cần hơn 5 giây để đăng ký lại, cuộc gọi
có thể bị `USER_NOT_REGISTERED`. Nếu gặp tình huống này nhiều thì nâng 5000 lên 8000 trong đoạn Lua.

Mã SQL áp dụng nằm ở `deployment/phase2c/fix-wake-dialplan.sql`. Sau khi chạy phải khởi động
lại `custompbx-host`. Bản sao lưu đoạn Lua cũ nằm ở `/root/backup-dialplan-action42-*.txt` trên VPS.

Cách hoàn tác: ghi lại nội dung cũ vào `dialplan_actions` id 42 rồi khởi động lại `custompbx-host`.

## 4. Gateway push (`miphone-pushgw`)

- Nghe sự kiện `sofia::register`, `sofia::unregister`, `miphone::wake` qua ESL.
- Lưu token đăng ký (APNs/FCM) trong file `tokens.json`; đặt heartbeat `miphone_gw_hb` mỗi 10 giây.
- Khi nhận `miphone::wake`: gửi push, chờ thiết bị đăng ký lại (tối đa `waitMs` = 10 giây),
  rồi đặt biến `miphone_ready` trên kênh cuộc gọi.
- Lỗi đã sửa (2026-12-03): token cũ của bản build trước giữ tiền tố team giả, làm topic APNs sai
  (`TopicDisallowed`). Topic hiện luôn bỏ phân đoạn đầu của `pn-param`, và token được lưu lại
  khi `prid`, `param` hoặc `provider` thay đổi.
- Cần làm thêm: ghi log ở mọi nhánh của `onWake` và luôn đặt `miphone_ready`
  (không token, push lỗi, hết giờ, ngoại lệ) để dialplan không phải chờ trọn thời gian.

## 5. Kiểm tra nhanh khi cuộc gọi vào không đổ chuông

1. OpenSIPS có thấy INVITE từ trunk không:
   `docker logs --since 10m opensips-host | grep "inbound trunk"`.
2. FreeSWITCH có xử lý `->02899962638` rồi `->1099` không (xem `Processing …`).
3. Ext 1099 có đăng ký không: `sofia status profile internal reg 1099`.
4. Dòng `miphone-wake … live= push=` có xuất hiện không; log gateway
   `docker logs --since 10m miphone-pushgw`.
5. Người gọi có cúp sớm không (`ORIGINATOR_CANCEL`) và sau bao lâu.

## 6. Nhiều tenant: dial-string và dialplan wake riêng (Phase 2p)

### 6.1 `dial-string` của mỗi domain
Mỗi dòng `directory_domains` phải có tham số `dial-string` trong `directory_domain_parameters`. Thiếu tham số này, FreeSWITCH trả
`MANDATORY_IE_MISSING` khi gọi `user/<ext>@<domain>` (gọi nội bộ, `bridge`, callback đều hỏng). Giá trị chuẩn, giống `td1.tekomi.vn`:

```
{sip_invite_domain=${dialed_domain},presence_id=${dialed_user}@${dialed_domain}}${sofia_contact(internal/${dialed_user}@${dialed_domain})}
```

Từ Phase 2p, `tenant-admin-api` tự đảm bảo điều này (`ensureDialStringForAllDomains`): chạy lúc khởi động và ở cuối `createTenant`,
idempotent (`ON CONFLICT DO NOTHING`). Test: `TestEnsureDialString` (`dial_string_test.go`, cần `DP_TEST_DSN` trỏ vào CSDL thử cô lập).

### 6.2 Dialplan wake theo tenant
Chỉ `Local_Extension` (tenant mặc định, domain `td1.tekomi.vn`) có sẵn đoạn Lua đánh thức. Tenant khác cần một extension song song trong
ngữ cảnh `default` (ví dụ `Local_Extension_demo`, điều kiện `^(11[0-9]{2})$`), vì:
- bridge `user/$1@demo.local` cần dial-string của domain đó;
- gateway push khóa token theo `user@domain`, nên header `wake-domain` phải đúng domain;
- `sofia status profile internal reg $1` không lọc domain, phải dùng `reg $1@<domain>` để không đếm nhầm thiết bị khi trùng số máy giữa các tenant.

Khuôn mẫu: `set hangup_after_bridge=true`, `set originate_timeout=45`, Lua (bản sao của `Local_Extension` với 3 chỗ thay domain), `bridge user/$1@<domain>`.
Logic chờ giữ nguyên: có thiết bị sống thì đổ chuông ngay; chỉ toàn thiết bị push thì chờ tối đa 5 giây.

### 6.3 Số echo 9196 và gọi lại 9197 của tenant demo
- `9196`: answer, phát lời chào, `echo`.
- `9197`: dialplan hẹn gọi lại sau 5 giây bằng **biểu thức** trong `set`, không phải ứng dụng `sched_api` (FreeSWITCH báo `Invalid Application sched_api`):

```
set       cb_sched=${sched_api(+5 none originate {origination_caller_id_number=9197,origination_caller_id_name=Echo_callback}user/${caller_id_number}@demo.local &echo())}
answer
playback  tone_stream://%(1000,0,400)
hangup    NORMAL_CLEARING
```
Lệnh hẹn giờ phải đứng **trước** `hangup`, nếu không nó không bao giờ chạy. Log `set(cb_sched=+OK Added: N)` là kết quả của biểu thức, không phải lỗi.

### 6.4 Lỗi cột NULL trong `dialplan_conditions`
Điều kiện dialplan có cột chuỗi NULL (break, regex, hour, mday, ...) làm custompbx không nạp extension đó, cuộc gọi trả `404 NO_ROUTE_DESTINATION`.
Các cột này giờ có `DEFAULT ''`, và code tạo template/gán DID ghi rõ chuỗi rỗng (Phase 2o). Khi sửa dialplan bằng SQL luôn dùng `''`, không dùng NULL,
rồi `docker restart custompbx-host` và thử bằng `originate loopback/<số>/default &park`.
