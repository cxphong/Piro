require('dotenv').config();
const { Whop } = require('../models');

const whop = [
    {
        name: 'Whop GirlFriend',
        api_key: process.env.WHOP_API_KEY,
        webhook_url: 'http://localhost:3000/whop/webhook',
        product_id: 'prod_4wvdtBfP6fWNg'
    }
]   

const seedWhop = async () => {
    if (!process.env.WHOP_API_KEY) throw new Error('chưa đặt WHOP_API_KEY trong .env');
    return await Whop.bulkCreate(whop);
}

module.exports = seedWhop;