const express = require('express');
const router = express.Router();
const { Payment, UserWhopMap } = require('../models');
const handlerProvider = require('../handler/handler-provider');

router.get('/', async (req, res) => {
    const payments = await Payment.findAll();
    res.json(payments);
});

router.post('/', async (req, res) => {
    
    const { provider } = req.body;
    const handler = Object.hasOwn(handlerProvider, provider) ? handlerProvider[provider] : null;

    if (!handler) {
        return res.status(400).json({ error: 'Provider not found' });
    }
    
    if (!req.session) {
        return res.status(401).json({ error: 'Session not found' });
    }
    
    try {
        await handler(req, res);
    } catch (e) {
        console.error('POST /payments error:', e);
        if (!res.headersSent) res.status(500).json({ error: 'internal' });
    }
});

router.get('/:id', async (req, res) => {
    // Khách chỉ xem được đơn của chính phiên thanh toán này
    if (!/^[0-9a-f-]{36}$/i.test(req.params.id)) return res.status(404).json({ error: 'not_found' });
    const payment = await Payment.findOne({ where: { id: req.params.id, session_id: req.session.id } });
    if (!payment) return res.status(404).json({ error: 'not_found' });
    res.json(payment);
});

router.put('/:id', async (req, res) => {
    const payment = await Payment.findByPk(req.params.id);
    await payment.update(req.body);
    res.json(payment);
});

router.delete('/:id', async (req, res) => {
    const payment = await Payment.findByPk(req.params.id);
    await payment.destroy();
    res.json({ message: 'Payment deleted' });
}); 

module.exports = router;